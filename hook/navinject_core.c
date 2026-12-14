// navinject — ptrace logger + speed camera injector for QtCarTMServer (Speed Cam Map, bench)
//
// Same hook as navtrace: int3 on TMNavServiceTask::processResponse(const QByteArray&),
// written via /proc/<pid>/mem (so the process's seccomp W^X policy is not involved).
// In log mode it behaves exactly like navtrace. In inject mode it additionally
// splices ONE extra RoadObject (a speed camera) into Route.road_object_data of
// the response, for the first -j responses, then goes back to log-only.
//
// Injection is done openly: no attempt is made to hide from or suppress the
// device's security monitoring. If an audit/alert fires, it fires.
//
//   navinject -p <pid> -n                     resolve + verify only, no attach
//   navinject -p <pid> -d /tmp/navdump        log (default: max 20 dumps, 600 s)
//   navinject -p <pid> -j 1 [-d /tmp/navdump] inject into the first response, then log
//            [-m maxdumps] [-t seconds] [-A] [-L limit] [-I id] [-C camid] [-T type]
//            [-s symbol] [-o hexoffset]
//
//   -j N   inject into the first N responses (default 0 = log only)
//   -A     also inject into Response.alternative_routes (default: main route only)
//   -L     speed_limit in metadata (0 = omit)                 default 50
//   -I     RoadObject id string                               default "poc-cam-1"
//   -C     camera_id in metadata                              default "poc-1"
//   -T     object_type                                        default 5 (FIXED_SPEED_CAM)
//   -O     write the cameras injected into the main route to this file (for camfetch's
//          ahead.json feed): "lat lon type limit id" per line, foot point on the route
//
// Anchor mode: the injected object copies coordinate, segment_index, edge_id,
// offset and alert from the FIRST road object the backend already put on that
// route, so it is guaranteed to sit on the route and (hopefully) render. Only
// type, id, category and the speed limit are ours. If the route has no existing
// object, the injected one gets no geometry (and probably will not draw) — that
// case is logged.
//
// Injection mechanism (plan 7.2, variant B, simplified):
//   1. build the enlarged body locally
//   2. remote-call malloc(len+24) in the target (RW heap, seccomp-safe)
//   3. write a fresh Qt4 QByteArray::Data there (ref=2, alloc=size=len,
//      data=region+24) followed by the new body
//   4. repoint the QByteArray's d pointer (*rsi) at that block
//   The original Data is abandoned (ref=2 => never freed => one small leak).
//   On any error the response is left completely untouched.
//
// Ctrl+C / SIGTERM / timeout: original byte restored, all threads detached.
// NEVER kill -9: that leaves the int3 in place (next call => SIGTRAP => restart).
//
// Fail-safe layers for the cases where that clean path does not run:
//   * crash of navinject itself (SIGSEGV/SIGBUS/SIGILL/SIGFPE/SIGABRT): a handler
//     on its own stack finishes a remote call in progress, rewinds the thread
//     stopped at the int3, restores the original byte and detaches that thread
//     before exiting (exit code 70). The kernel detaches the other threads.
//   * navinject killed with SIGKILL (OOM killer, kill -9): a guard process
//     ("nj-guard", forked before attaching, ignores TERM/INT/HUP) blocks on a
//     pipe, sees EOF when navinject is gone, waits for the kernel's detach and
//     restores the byte. It costs no CPU while it waits.
//   * both gone (the whole cgroup killed): `navinject -p <pid> -r` repairs it.
//     The service runs it before every attach and after every unclean cycle,
//     the remove hook after the service has stopped. It terminates a stale
//     navinject that still holds the target (TERM, waits for its own clean
//     detach), then restores the byte only if memory is exactly the file's
//     bytes with an int3 in front; anything else is left untouched.
// Residual risk that no layer can cover: a SIGKILL in the few milliseconds a
// nav thread is stopped at the int3 or inside the remote malloc.
//
// Exit codes: 0 clean detach, 1 error before attach (nothing changed),
// 2 usage, 3 the target died of a crash signal while attached, 4 (-r) target
// held by another tracer, 5 (-r / attach) memory differs from the file,
// 6 a stale int3 is present (run -r), 70 navinject crashed (hook restored).
//
// Build: gcc -O2 -static -Wall -o navinject navinject.c -lm

#define _GNU_SOURCE
#include <dirent.h>
#include <elf.h>
#include <math.h>
#include <errno.h>
#include <fcntl.h>
#include <signal.h>
#include <stdarg.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/prctl.h>
#include <sys/ptrace.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <sys/time.h>
#include <sys/types.h>
#include <sys/uio.h>
#include <sys/user.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#define DEFAULT_SYM "_ZN16TMNavServiceTask15processResponseERK10QByteArray"
#define MAX_TIDS 8192
#define MAX_BODY (64 * 1024 * 1024)

static pid_t PID;
static uint64_t ADDR;
static uint8_t ORIG;
static int MEMFD = -1;
static int bp_active;
static volatile sig_atomic_t stop_req;
static int proc_gone;
static uint8_t WANT[16];         // the hooked function's first 16 bytes as in the executable file

// What the crash handler needs to hand a nav thread back in a sane state. Set by the
// main path only while that thread is in our hands.
static volatile pid_t g_hit_tid;              // thread stopped at our int3 / stepping over it
static volatile sig_atomic_t g_in_rcall;      // ... and currently running a remote call
static struct user_regs_struct g_rcall_saved; // its registers before the remote call
static int target_crash_sig;                  // the target died of this signal while attached

static uint64_t MALLOC;          // target address of libc malloc (inject mode)
static int inject_left;          // responses still to inject into
static int do_alt;               // also inject into alternative_routes
static int inj_type = 5, inj_cat = 3, inj_limit = 50;
static const char *inj_id = "poc-cam-1";
static const char *inj_cam = "poc-1";
static double free_frac = 0.5;   // free placement: fraction along the route shape

// -M camera list: each snapped onto the nearest route shape point.
// dkind: direction of the measured traffic: 0 both/unknown, 't' toward (dlat,dlon),
// 'f' away from (dlat,dlon), 'c' compass bearing ddeg.
typedef struct { double lat, lon, dlat, dlon; int type, limit, ddeg; char dkind; char id[48]; } Cam;
static Cam *cams; static int cams_n; static double snap_m = 200.0;
static int have_M;   // -M was given: inject exactly the listed cameras (empty list => nothing)
static const char *cams_path;    // -M file, re-read at a hit when it changed (mtime/size/inode)
static struct stat cams_st; static int cams_st_ok;
static const char *route_path;   // -R: main route shape written here (after resume, only on change)
static uint64_t route_hash;
static void reload_cams(void);

static pid_t tids[MAX_TIDS];
static int ntids;

static double now_ms(void);
static void logf_(const char *fmt, ...) __attribute__((format(printf, 1, 2)));
static void logf_(const char *fmt, ...) {
    struct timeval tv; gettimeofday(&tv, NULL);
    struct tm tm; localtime_r(&tv.tv_sec, &tm);
    fprintf(stderr, "[navinject %02d:%02d:%02d.%03ld] ", tm.tm_hour, tm.tm_min, tm.tm_sec, (long)tv.tv_usec / 1000);
    va_list ap; va_start(ap, fmt); vfprintf(stderr, fmt, ap); va_end(ap);
    fputc('\n', stderr);
}

static int has_tid(pid_t t) { for (int i = 0; i < ntids; i++) if (tids[i] == t) return 1; return 0; }
static void add_tid(pid_t t) { if (!has_tid(t) && ntids < MAX_TIDS) tids[ntids++] = t; }
static void del_tid(pid_t t) { for (int i = 0; i < ntids; i++) if (tids[i] == t) { tids[i] = tids[--ntids]; return; } }

static void xpread(int fd, void *b, size_t n, off_t o) { if (pread(fd, b, n, o) != (ssize_t)n) memset(b, 0, n); }

static int rmem(uint64_t a, void *buf, size_t n) { return pread(MEMFD, buf, n, (off_t)a) == (ssize_t)n ? 0 : -1; }
static int wmem(uint64_t a, const void *buf, size_t n) { return pwrite(MEMFD, buf, n, (off_t)a) == (ssize_t)n ? 0 : -1; }

// ------------------------------------------------------------------ protobuf: growable buffer

typedef struct { uint8_t *p; size_t n, cap; } Buf;
static int bgrow(Buf *b, size_t need) {
    if (b->n + need <= b->cap) return 0;
    size_t c = b->cap ? b->cap : 256;
    while (c < b->n + need) c *= 2;
    uint8_t *q = realloc(b->p, c); if (!q) return -1;
    b->p = q; b->cap = c; return 0;
}
static int bput(Buf *b, uint8_t c) { if (bgrow(b, 1)) return -1; b->p[b->n++] = c; return 0; }
static int bputs(Buf *b, const uint8_t *s, size_t n) { if (bgrow(b, n)) return -1; memcpy(b->p + b->n, s, n); b->n += n; return 0; }
static int bvar(Buf *b, uint64_t v) { do { uint8_t c = v & 0x7f; v >>= 7; if (v) c |= 0x80; if (bput(b, c)) return -1; } while (v); return 0; }
static int btag(Buf *b, int f, int w) { return bvar(b, ((uint64_t)f << 3) | w); }
static int bf64(Buf *b, double d) { uint8_t a[8]; memcpy(a, &d, 8); return bputs(b, a, 8); }   // x86 is little-endian
static int blen(Buf *b, int f, const uint8_t *s, size_t n) { if (btag(b, f, 2) || bvar(b, n) || bputs(b, s, n)) return -1; return 0; }
static int bstr(Buf *b, int f, const char *s) { return blen(b, f, (const uint8_t *)s, strlen(s)); }

// ------------------------------------------------------------------ protobuf: parser

static int uvarint(const uint8_t *b, size_t len, size_t *pp, uint64_t *out) {
    uint64_t r = 0; int s = 0; size_t p = *pp;
    for (;;) {
        if (p >= len) return -1;
        uint8_t c = b[p++];
        r |= (uint64_t)(c & 0x7f) << s;
        if (!(c & 0x80)) { *pp = p; *out = r; return 0; }
        s += 7; if (s > 63) return -1;
    }
}

// One field. Offsets are indices into b.
typedef struct { const uint8_t *b; size_t len, p; size_t tstart, vstart, vend; int f, w; uint64_t v; } Walk;

// 1 = field read, 0 = clean end, -1 = malformed.
static int wnext(Walk *w) {
    if (w->p >= w->len) return 0;
    w->tstart = w->p;
    uint64_t k; if (uvarint(w->b, w->len, &w->p, &k)) return -1;
    w->f = (int)(k >> 3); w->w = (int)(k & 7);
    if (w->f == 0) return -1;
    w->vstart = w->p; w->v = 0;
    // Every length is checked against what is left BEFORE advancing: a huge
    // length must not wrap w->p around (that would pass a "p > len" test and
    // send the nested walks out of bounds -> navinject crash -> int3 left behind).
    size_t left;
    if (w->w == 0) { if (uvarint(w->b, w->len, &w->p, &w->v)) return -1; }
    else if (w->w == 1) { if (w->len - w->p < 8) return -1; w->p += 8; }
    else if (w->w == 5) { if (w->len - w->p < 4) return -1; w->p += 4; }
    else if (w->w == 2) {
        uint64_t n; if (uvarint(w->b, w->len, &w->p, &n)) return -1;
        left = w->len - w->p;
        if (n > left) return -1;
        w->vstart = w->p; w->p += (size_t)n;
    }
    else return -1;
    w->vend = w->p;
    return 1;
}

// Clean-message check: walk to the end without error.
static int pb_valid(const uint8_t *b, size_t len) {
    Walk w = { .b = b, .len = len, .p = 0 }; int r;
    while ((r = wnext(&w)) == 1) {}
    return r == 0;
}

// ------------------------------------------------------------------ anchor

typedef struct {
    int have_coord; double lat, lon;
    int have_seg; int32_t seg;
    int have_edge; uint64_t edge;
    int have_off; double off;
    int have_alert; int aseg_set; int32_t aseg; int aoff_set; double aoff;
} Anchor;

// First RoadObject bytes on a route: field 18 (RoadObjectData), inner field 1.
static int first_object(const uint8_t *route, size_t rlen, const uint8_t **ob, size_t *olen) {
    Walk w = { .b = route, .len = rlen, .p = 0 }; int r;
    while ((r = wnext(&w)) == 1) {
        if (w.f != 18 || w.w != 2) continue;
        Walk u = { .b = route + w.vstart, .len = w.vend - w.vstart, .p = 0 }; int ur;
        while ((ur = wnext(&u)) == 1)
            if (u.f == 1 && u.w == 2) { *ob = route + w.vstart + u.vstart; *olen = u.vend - u.vstart; return 0; }
    }
    return -1;
}

static void decode_anchor(const uint8_t *ob, size_t ol, Anchor *a) {
    memset(a, 0, sizeof *a);
    Walk w = { .b = ob, .len = ol, .p = 0 }; int r;
    while ((r = wnext(&w)) == 1) {
        switch (w.f) {
        case 2:
            if (w.w != 2) break;
            { Walk c = { .b = ob + w.vstart, .len = w.vend - w.vstart, .p = 0 }; int cr;
              while ((cr = wnext(&c)) == 1) {
                  if (c.f == 1 && c.w == 1) { memcpy(&a->lat, c.b + c.vstart, 8); a->have_coord = 1; }
                  if (c.f == 2 && c.w == 1) { memcpy(&a->lon, c.b + c.vstart, 8); }
              } }
            break;
        case 3: if (w.w == 0) { a->seg = (int32_t)w.v; a->have_seg = 1; } break;
        case 4: if (w.w == 0) { a->edge = w.v; a->have_edge = 1; } break;
        case 7: if (w.w == 1) { memcpy(&a->off, w.b + w.vstart, 8); a->have_off = 1; } break;
        case 8:
            if (w.w != 2) break;
            { a->have_alert = 1;
              Walk c = { .b = ob + w.vstart, .len = w.vend - w.vstart, .p = 0 }; int cr;
              while ((cr = wnext(&c)) == 1) {
                  if (c.f == 1 && c.w == 0) { a->aseg = (int32_t)c.v; a->aseg_set = 1; }
                  if (c.f == 2 && c.w == 1) { memcpy(&a->aoff, c.b + c.vstart, 8); a->aoff_set = 1; }
              } }
            break;
        }
    }
}

// ------------------------------------------------------------------ free placement (route shape)

// Decoded polyline6 vertices, all legs concatenated (route-global index).
typedef struct { double *lat, *lng; size_t n, cap; } Shape;
static void sh_free(Shape *s) { free(s->lat); free(s->lng); s->lat = s->lng = NULL; s->n = s->cap = 0; }
static void sh_add(Shape *s, double la, double ln) {
    if (s->n >= s->cap) { s->cap = s->cap ? s->cap * 2 : 1024; s->lat = realloc(s->lat, s->cap * sizeof(double)); s->lng = realloc(s->lng, s->cap * sizeof(double)); }
    if (!s->lat || !s->lng) return;
    s->lat[s->n] = la; s->lng[s->n] = ln; s->n++;
}

// One zig-zag-encoded polyline chunk (Google polyline, precision 1e6).
static int poly_next(const uint8_t *s, size_t len, size_t *pp, long *out) {
    long r = 0; int sh = 0, c; size_t p = *pp;
    do { if (p >= len) return -1; c = (int)s[p++] - 63; r |= (long)(c & 0x1f) << sh; sh += 5; } while (c >= 0x20 && sh < 64);
    *pp = p; *out = (r & 1) ? ~(r >> 1) : (r >> 1); return 0;
}
static void poly6_decode(const uint8_t *s, size_t len, Shape *out) {
    size_t p = 0; long lat = 0, lng = 0;
    while (p < len) { long dlat, dlng; if (poly_next(s, len, &p, &dlat) || poly_next(s, len, &p, &dlng)) break; lat += dlat; lng += dlng; sh_add(out, lat / 1e6, lng / 1e6); }
}

// Route.valhalla_route(6) -> trip(1) -> legs(3) -> shape(7); legs concatenated.
static int collect_shape(const uint8_t *route, size_t rlen, Shape *out) {
    Walk w = { .b = route, .len = rlen, .p = 0 }; int r;
    const uint8_t *vr = NULL; size_t vrl = 0;
    while ((r = wnext(&w)) == 1) if (w.f == 6 && w.w == 2) { vr = route + w.vstart; vrl = w.vend - w.vstart; break; }
    if (!vr) return -1;
    Walk v = { .b = vr, .len = vrl, .p = 0 };
    const uint8_t *tr = NULL; size_t trl = 0;
    while ((r = wnext(&v)) == 1) if (v.f == 1 && v.w == 2) { tr = vr + v.vstart; trl = v.vend - v.vstart; break; }
    if (!tr) return -1;
    Walk t = { .b = tr, .len = trl, .p = 0 };
    while ((r = wnext(&t)) == 1) {
        if (t.f != 3 || t.w != 2) continue;
        const uint8_t *lg = tr + t.vstart; size_t lgl = t.vend - t.vstart;
        Walk l = { .b = lg, .len = lgl, .p = 0 }; int lr;
        while ((lr = wnext(&l)) == 1) if (l.f == 7 && l.w == 2) { poly6_decode(lg + l.vstart, l.vend - l.vstart, out); break; }
    }
    return out->n ? 0 : -1;
}

// Build an anchor from a point on the route shape (free placement). offset 0 =
// camera sits exactly on shape[idx]; alert a few vertices earlier.
static int free_anchor(const uint8_t *route, size_t rlen, Anchor *a) {
    Shape sh = {0};
    if (collect_shape(route, rlen, &sh) != 0 || sh.n == 0) { sh_free(&sh); return -1; }
    size_t idx = (size_t)((double)sh.n * free_frac);
    if (idx >= sh.n) idx = sh.n - 1;
    memset(a, 0, sizeof *a);
    a->have_coord = 1; a->lat = sh.lat[idx]; a->lon = sh.lng[idx];
    a->have_seg = 1; a->seg = (int32_t)idx;
    a->have_alert = 1; a->aseg_set = 1; a->aseg = (int32_t)(idx > 8 ? idx - 8 : 0);
    logf_("  free placement: shape %zu pts, camera at idx %zu (%.6f,%.6f)", sh.n, idx, a->lat, a->lon);
    sh_free(&sh);
    return 0;
}

// ------------------------------------------------------------------ encode

// Encode a RoadObject into out (no length prefix). Mirrors encodeRoadObject in navhook.js.
static int enc_roadobject(Buf *out, const Anchor *a, int type, int cat, int limit, const char *id, const char *cam) {
    if (id && *id && bstr(out, 9, id)) return -1;
    if (btag(out, 1, 0) || bvar(out, (uint64_t)type)) return -1;
    if (cat && (btag(out, 6, 0) || bvar(out, (uint64_t)cat))) return -1;
    if (a->have_coord) {
        Buf c = {0};
        if (btag(&c, 1, 1) || bf64(&c, a->lat) || btag(&c, 2, 1) || bf64(&c, a->lon) || blen(out, 2, c.p, c.n)) { free(c.p); return -1; }
        free(c.p);
    }
    if (a->have_seg && a->seg && (btag(out, 3, 0) || bvar(out, (uint64_t)(uint32_t)a->seg))) return -1;
    if (a->have_edge && a->edge && (btag(out, 4, 0) || bvar(out, a->edge))) return -1;
    if (a->have_off && a->off != 0.0 && (btag(out, 7, 1) || bf64(out, a->off))) return -1;
    if (limit || (cam && *cam)) {
        Buf m = {0}; int bad = 0;
        if (limit) bad |= btag(&m, 1, 0) || bvar(&m, (uint64_t)limit);
        if (cam && *cam) bad |= bstr(&m, 2, cam);
        if (limit) bad |= btag(&m, 3, 0) || bvar(&m, (uint64_t)limit);   // real objects repeat the limit in 5.3
        bad |= blen(out, 5, m.p, m.n);
        free(m.p); if (bad) return -1;
    }
    if (a->have_alert) {
        Buf al = {0}; int bad = 0;
        if (a->aseg_set && a->aseg) bad |= btag(&al, 1, 0) || bvar(&al, (uint64_t)(uint32_t)a->aseg);
        if (a->aoff_set && a->aoff != 0.0) bad |= btag(&al, 2, 1) || bf64(&al, a->aoff);
        bad |= blen(out, 8, al.p, al.n);
        free(al.p); if (bad) return -1;
    }
    return 0;
}

#define EARTH_R 6371008.8
#define DEG2RAD (M_PI / 180)
#define M_PER_DEG (EARTH_R * DEG2RAD)

// Distance in metres from camera c to segment a-b (lat/lng in degrees), using a
// local equirectangular projection around c (error << 1 m at snap radii of a
// few hundred metres). *t = position of the foot point along a-b, in [0,1].
static double seg_dist(const Cam *c, double coslat, double alat, double alng, double blat, double blng, double *t) {
    double ax = (alng - c->lon) * coslat * M_PER_DEG, ay = (alat - c->lat) * M_PER_DEG;
    double bx = (blng - c->lon) * coslat * M_PER_DEG, by = (blat - c->lat) * M_PER_DEG;
    double dx = bx - ax, dy = by - ay, l2 = dx * dx + dy * dy, u = 0;
    if (l2 > 0) { u = -(ax * dx + ay * dy) / l2; if (u < 0) u = 0; else if (u > 1) u = 1; }
    double px = ax + u * dx, py = ay + u * dy;
    *t = u;
    return sqrt(px * px + py * py);
}

// cams[] is sorted by lat (main): first index with lat >= v.
static int cams_lower_bound(double v) {
    int lo = 0, hi = cams_n;
    while (lo < hi) { int mid = (lo + hi) / 2; if (cams[mid].lat < v) lo = mid + 1; else hi = mid; }
    return lo;
}
static int cam_cmp_lat(const void *a, const void *b) {
    double x = ((const Cam *)a)->lat, y = ((const Cam *)b)->lat;
    return (x > y) - (x < y);
}

// Snap every camera onto the route shape: for each shape SEGMENT (not just its
// vertices -- on long straights vertices can be far apart) look only at the
// cameras inside the segment's lat band +- snap radius (binary search on the
// lat-sorted list), then check lon and the exact point-to-segment distance.
// Cost ~ O(segments * log(cams) + candidates), so a country-wide list is fine
// while the target thread is stopped. best_seg[ci] = -1 if not within snap_m.
static void snap_cams(const Shape *sh, int *best_seg, double *best_d, double *best_t) {
    for (int ci = 0; ci < cams_n; ci++) { best_seg[ci] = -1; best_d[ci] = snap_m; best_t[ci] = 0; }
    if (sh->n == 0 || cams_n == 0) return;
    double dlat = snap_m / M_PER_DEG;
    size_t nseg = sh->n > 1 ? sh->n - 1 : 1;   // a single point is a zero-length segment
    for (size_t i = 0; i < nseg; i++) {
        size_t j = sh->n > 1 ? i + 1 : i;
        double la0 = sh->lat[i], ln0 = sh->lng[i], la1 = sh->lat[j], ln1 = sh->lng[j];
        double latmin = fmin(la0, la1) - dlat, latmax = fmax(la0, la1) + dlat;
        // lon margin: widest at the highest |lat| of the band
        double cl = cos(fmin(89.0, fmax(fabs(latmin), fabs(latmax))) * DEG2RAD);
        double dlon = dlat / (cl > 1e-6 ? cl : 1e-6);
        double lonmin = fmin(ln0, ln1) - dlon, lonmax = fmax(ln0, ln1) + dlon;
        for (int ci = cams_lower_bound(latmin); ci < cams_n && cams[ci].lat <= latmax; ci++) {
            if (cams[ci].lon < lonmin || cams[ci].lon > lonmax) continue;
            double t, d = seg_dist(&cams[ci], cos(cams[ci].lat * DEG2RAD), la0, ln0, la1, ln1, &t);
            if (d <= best_d[ci]) { best_d[ci] = d; best_seg[ci] = (int)i; best_t[ci] = t; }
        }
    }
}

#define ALERT_M 300.0   // alert point: this many metres before the camera along the route

typedef struct { int ci, seg; double lat, lon, off; } MObj;
static int mobj_cmp(const void *x, const void *y) {
    const MObj *a = x, *b = y;
    if (a->seg != b->seg) return a->seg < b->seg ? -1 : 1;
    return (a->off > b->off) - (a->off < b->off);
}
static double geo_dist(double la0, double ln0, double la1, double ln1) {
    double k = cos((la0 + la1) / 2 * DEG2RAD);
    return hypot((la1 - la0) * M_PER_DEG, (ln1 - ln0) * k * M_PER_DEG);
}
static double seg_len(const Shape *sh, size_t i) {
    return i + 1 < sh->n ? geo_dist(sh->lat[i], sh->lng[i], sh->lat[i + 1], sh->lng[i + 1]) : 0;
}
// Direction check for -M cameras. cum[i] = metres from the route start to
// shape point i. A camera measures the other direction when
//  - to/from a place near the route (<= DIR_ONROUTE_M): the place lies behind
//    the camera on the route (to) or ahead of it (from), by DIR_ALONG_M;
//  - to/from a place off the route: over +-DIR_SPAN_M of route around the
//    camera the distance to the place grows (to) or shrinks (from) by DIR_DELTA_M;
//  - a compass bearing: the route's bearing over +-DIR_WIN_M differs by more
//    than DIR_MAX_DIFF degrees.
// Anything less clear keeps the camera.
#define DIR_ONROUTE_M 3000.0
#define DIR_ALONG_M   200.0
#define DIR_SPAN_M    1500.0
#define DIR_DELTA_M   300.0
#define DIR_WIN_M     300.0
#define DIR_MAX_DIFF  120.0

static double *route_cum(const Shape *sh) {
    double *c = malloc(sh->n * sizeof(double));
    if (!c) return NULL;
    c[0] = 0;
    for (size_t i = 1; i < sh->n; i++) c[i] = c[i - 1] + seg_len(sh, i - 1);
    return c;
}
// point at distance d along the route
static void route_point(const Shape *sh, const double *cum, double d, double *lat, double *lon) {
    if (d <= 0 || sh->n < 2) { *lat = sh->lat[0]; *lon = sh->lng[0]; return; }
    size_t lo = 0, hi = sh->n - 1;
    if (d >= cum[hi]) { *lat = sh->lat[hi]; *lon = sh->lng[hi]; return; }
    while (hi - lo > 1) { size_t mid = (lo + hi) / 2; if (cum[mid] <= d) lo = mid; else hi = mid; }
    double l = cum[hi] - cum[lo], t = l > 0 ? (d - cum[lo]) / l : 0;
    *lat = sh->lat[lo] + t * (sh->lat[hi] - sh->lat[lo]);
    *lon = sh->lng[lo] + t * (sh->lng[hi] - sh->lng[lo]);
}
// nearest point of the route to (lat,lon): distance along the route and from it
static void route_project(const Shape *sh, const double *cum, double lat, double lon, double *along, double *off) {
    Cam c; memset(&c, 0, sizeof c); c.lat = lat; c.lon = lon;
    double cl = cos(lat * DEG2RAD), best = 1e18, ba = 0;
    for (size_t i = 0; i + 1 < sh->n; i++) {
        double t, d = seg_dist(&c, cl, sh->lat[i], sh->lng[i], sh->lat[i + 1], sh->lng[i + 1], &t);
        if (d < best) { best = d; ba = cum[i] + t * (cum[i + 1] - cum[i]); }
    }
    if (sh->n == 1) best = geo_dist(lat, lon, sh->lat[0], sh->lng[0]);
    *along = ba; *off = best;
}
static double bearing_deg(double la0, double lo0, double la1, double lo1) {
    double y = sin((lo1 - lo0) * DEG2RAD) * cos(la1 * DEG2RAD);
    double x = cos(la0 * DEG2RAD) * sin(la1 * DEG2RAD) - sin(la0 * DEG2RAD) * cos(la1 * DEG2RAD) * cos((lo1 - lo0) * DEG2RAD);
    return fmod(atan2(y, x) / DEG2RAD + 360.0, 360.0);
}
static double ang_diff(double a, double b) { return fabs(fmod(a - b + 540.0, 360.0) - 180.0); }

// 1 = the camera at distance `along` measures the other direction of this route.
static int opposite_dir(const Shape *sh, const double *cum, const Cam *cm, double along) {
    if (!cm->dkind || !cum) return 0;
    double la0, lo0, la1, lo1;
    if (cm->dkind == 'c') {
        route_point(sh, cum, along - DIR_WIN_M, &la0, &lo0);
        route_point(sh, cum, along + DIR_WIN_M, &la1, &lo1);
        return ang_diff(bearing_deg(la0, lo0, la1, lo1), cm->ddeg) > DIR_MAX_DIFF;
    }
    int toward = cm->dkind == 't';
    double pa, poff;
    route_project(sh, cum, cm->dlat, cm->dlon, &pa, &poff);
    if (poff <= DIR_ONROUTE_M) {
        if (pa < along - DIR_ALONG_M) return toward;    // place behind: route runs away from it
        if (pa > along + DIR_ALONG_M) return !toward;   // place ahead: route runs toward it
        return 0;
    }
    route_point(sh, cum, along - DIR_SPAN_M, &la0, &lo0);
    route_point(sh, cum, along + DIR_SPAN_M, &la1, &lo1);
    double delta = geo_dist(la1, lo1, cm->dlat, cm->dlon) - geo_dist(la0, lo0, cm->dlat, cm->dlon);
    if (delta > DIR_DELTA_M) return toward;     // getting farther from the place
    if (delta < -DIR_DELTA_M) return !toward;   // getting closer
    return 0;
}

// The point back_m metres before (seg, off) along the shape, as segment + offset.
static void alert_point(const Shape *sh, int seg, double off, double back_m, int32_t *aseg, double *aoff) {
    double left = back_m;
    if (off >= left) { *aseg = seg; *aoff = off - left; return; }
    left -= off;
    for (int i = seg - 1; i >= 0; i--) {
        double l = seg_len(sh, (size_t)i);
        if (l >= left) { *aseg = i; *aoff = l - left; return; }
        left -= l;
    }
    *aseg = 0; *aoff = 0;   // route starts closer than back_m
}

// Build our RoadObject entries for a route (field 1 each, merged into the
// route's RoadObjectData by merge_route): with -M a snapped object per nearby
// camera, otherwise one free/anchor object.
// *count = objects built. NULL when there is nothing to add.
// -O: the cameras actually injected into the MAIN route of the last route response,
// one line each: "<lat> <lon> <type> <limit> <id>", lat/lon = the foot point on the
// route. Built during the hit, committed when the injection went through (empty when
// it did not), written after resume and only when the bytes changed (tmp + rename).
// camfetch turns it into the ahead.json feed for other packages.
static const char *rcams_path;
static Buf rc_build, rc_next, rc_written;
static int rc_on, rc_main_seen, rc_dirty, rc_written_ok;
static void rc_commit(int ok) {
    if (!rcams_path || !rc_main_seen) return;   // a response without a main route says nothing
    rc_next.n = 0;
    if (ok && rc_build.n && bputs(&rc_next, rc_build.p, rc_build.n)) rc_next.n = 0;
    rc_dirty = 1;
}
static void write_routecams(void) {
    if (!rcams_path || !rc_dirty) return;
    rc_dirty = 0;
    if (rc_written_ok && rc_written.n == rc_next.n && (!rc_next.n || !memcmp(rc_written.p, rc_next.p, rc_next.n))) return;
    static const char hdr[] = "# navinject: cameras injected into the main route (lat lon = foot point on the route)\n";
    char tmp[512]; snprintf(tmp, sizeof tmp, "%s.tmp", rcams_path);
    int fd = open(tmp, O_WRONLY | O_CREAT | O_TRUNC | O_CLOEXEC, 0644);
    int bad = fd < 0 || write(fd, hdr, sizeof hdr - 1) != (ssize_t)(sizeof hdr - 1) ||
              (rc_next.n && write(fd, rc_next.p, rc_next.n) != (ssize_t)rc_next.n);
    if (fd >= 0) close(fd);
    if (bad || rename(tmp, rcams_path)) { logf_("routecams: write %s failed: %s", rcams_path, strerror(errno)); return; }
    rc_written.n = 0; if (rc_next.n) bputs(&rc_written, rc_next.p, rc_next.n);
    rc_written_ok = 1;
}

static uint8_t *build_f18(const uint8_t *route, size_t rlen, size_t *outlen, int *count) {
    Buf objs = {0}; *count = 0;
    if (cams_n > 0) {
        // Encode like Tesla's own objects (checked against fixture.bin): the
        // coordinate is the foot point ON the route line, segment_index is the
        // shape point that starts that segment, offset = metres from it to the
        // foot point, the alert point lies ALERT_M earlier along the route, and
        // the objects are in route order.
        Shape sh = {0};
        int *bseg = malloc(cams_n * sizeof(int)); double *bdist = malloc(cams_n * sizeof(double));
        double *bt = malloc(cams_n * sizeof(double)); MObj *mo = malloc(cams_n * sizeof(MObj)); double *cum = NULL;
        if (bseg && bdist && bt && mo && collect_shape(route, rlen, &sh) == 0 && sh.n > 0) {
            // only a main route WITH a shape speaks for routecams: a traffic update without one
            // must not empty it (bench 2026-12-06)
            if (rc_on) rc_main_seen = 1;
            double t0 = now_ms(); int nm = 0, nopp = 0;
            cum = route_cum(&sh);   // NULL (out of memory): no direction check
            snap_cams(&sh, bseg, bdist, bt);
            for (int ci = 0; ci < cams_n; ci++) {
                int bi = bseg[ci];
                if (bi < 0) continue;
                size_t j = (size_t)bi + 1 < sh.n ? (size_t)bi + 1 : (size_t)bi;
                double t = bt[ci];
                MObj *m = &mo[nm++];
                m->ci = ci; m->seg = bi;
                m->lat = sh.lat[bi] + t * (sh.lat[j] - sh.lat[bi]);
                m->lon = sh.lng[bi] + t * (sh.lng[j] - sh.lng[bi]);
                m->off = t * seg_len(&sh, (size_t)bi);
                if (cams[ci].dkind && opposite_dir(&sh, cum, &cams[ci], cum ? cum[bi] + m->off : 0)) {
                    nm--; nopp++;   // measures the opposite direction of this route
                }
            }
            qsort(mo, nm, sizeof *mo, mobj_cmp);
            int last = -1;
            for (int k = 0; k < nm; k++) {
                MObj *m = &mo[k];
                // the same camera twice in the list (manual + blitzer.de): keep the first
                if (last >= 0 && geo_dist(mo[last].lat, mo[last].lon, m->lat, m->lon) < 15 &&
                    cams[mo[last].ci].type == cams[m->ci].type) continue;
                Anchor a; memset(&a, 0, sizeof a);
                a.have_coord = 1; a.lat = m->lat; a.lon = m->lon;
                a.have_seg = 1; a.seg = m->seg;
                a.have_off = 1; a.off = m->off;
                a.have_alert = 1; a.aseg_set = 1; a.aoff_set = 1;
                alert_point(&sh, m->seg, m->off, ALERT_M, &a.aseg, &a.aoff);
                Buf o = {0};
                if (enc_roadobject(&o, &a, cams[m->ci].type, 3, cams[m->ci].limit, cams[m->ci].id, cams[m->ci].id) == 0 && blen(&objs, 1, o.p, o.n) == 0) {
                    (*count)++; last = k;
                    if (rc_on) {
                        char ln[128];
                        int n = snprintf(ln, sizeof ln, "%.6f %.6f %d %d %s\n", m->lat, m->lon, cams[m->ci].type, cams[m->ci].limit, cams[m->ci].id);
                        if (n > 0 && n < (int)sizeof ln) bputs(&rc_build, (const uint8_t *)ln, (size_t)n);
                    }
                }
                free(o.p);
            }
            logf_("  -M: %d of %d cameras within %.0f m of the route shape, %d other direction (%zu pts, %.1f ms)", *count, cams_n, snap_m, nopp, sh.n, now_ms() - t0);
        }
        free(bseg); free(bdist); free(bt); free(mo); free(cum);
        sh_free(&sh);
    } else if (!have_M) {
        // free-placement POC mode (no -M list): anchor one synthetic object
        Anchor a; memset(&a, 0, sizeof a);
        const uint8_t *ob; size_t ol;
        if (first_object(route, rlen, &ob, &ol) == 0) decode_anchor(ob, ol, &a);
        else if (free_anchor(route, rlen, &a) != 0) { free(objs.p); return NULL; }
        Buf o = {0};
        if (enc_roadobject(&o, &a, inj_type, inj_cat, inj_limit, inj_id, inj_cam) == 0 && blen(&objs, 1, o.p, o.n) == 0) *count = 1;
        free(o.p);
    }
    if (*count == 0) { free(objs.p); return NULL; }
    *outlen = objs.n; return objs.p;   // RoadObject entries (field 1 each), merged by merge_route
}

// ------------------------------------------------------------------ merge into the route

// Tesla sends ONE RoadObjectData (route field 18) with its objects sorted by
// segment_index. A second field 18 appended after it leaves the merged list
// unsorted (or ignored, depending on the reader), and the map then draws only
// Tesla's own objects. So the route is rebuilt with a single field 18 at the
// place of the original one: Tesla's objects and ours, sorted by segment and
// offset; other RoadObjectData fields are kept as they are.
typedef struct { const uint8_t *p; size_t n; int32_t seg; double off; int ord; } RObj;
static int robj_cmp(const void *x, const void *y) {
    const RObj *a = x, *b = y;
    if (a->seg != b->seg) return a->seg < b->seg ? -1 : 1;
    if (a->off != b->off) return a->off < b->off ? -1 : 1;
    return a->ord - b->ord;   // stable: Tesla's first at the same place
}
static int robj_add(RObj **v, int *n, int *cap, const uint8_t *p, size_t len) {
    if (*n >= *cap) { int c = *cap ? *cap * 2 : 32; RObj *q = realloc(*v, c * sizeof(RObj)); if (!q) return -1; *v = q; *cap = c; }
    Anchor a; decode_anchor(p, len, &a);
    RObj *o = &(*v)[*n];
    o->p = p; o->n = len; o->seg = a.have_seg ? a.seg : 0; o->off = a.have_off ? a.off : 0; o->ord = *n;
    (*n)++;
    return 0;
}
// Entries of one RoadObjectData body: field 1 into *v, anything else raw into *other.
static int robj_collect(const uint8_t *b, size_t len, RObj **v, int *n, int *cap, Buf *other) {
    Walk w = { .b = b, .len = len, .p = 0 }; int r;
    while ((r = wnext(&w)) == 1) {
        if (w.f == 1 && w.w == 2) { if (robj_add(v, n, cap, b + w.vstart, w.vend - w.vstart)) return -1; }
        else if (other && bputs(other, b + w.tstart, w.vend - w.tstart)) return -1;
    }
    return r < 0 ? -1 : 0;
}
// out = route with our objects (objs: field-1 entries) merged into its RoadObjectData.
static int merge_route(const uint8_t *route, size_t rlen, const uint8_t *objs, size_t on, Buf *out, int *tesla_n) {
    RObj *v = NULL; int n = 0, cap = 0, bad = 0; Buf other = {0}, rod = {0};
    Walk w = { .b = route, .len = rlen, .p = 0 }; int r;
    while ((r = wnext(&w)) == 1)
        if (w.f == 18 && w.w == 2 && robj_collect(route + w.vstart, w.vend - w.vstart, &v, &n, &cap, &other)) { bad = 1; break; }
    if (r < 0) bad = 1;
    *tesla_n = n;
    if (!bad) bad = robj_collect(objs, on, &v, &n, &cap, NULL);
    if (!bad) {
        qsort(v, n, sizeof *v, robj_cmp);
        bad = bputs(&rod, other.p ? other.p : (const uint8_t *)"", other.n);
        for (int i = 0; i < n && !bad; i++) bad = blen(&rod, 1, v[i].p, v[i].n);
    }
    int placed = 0;
    if (!bad) {
        Walk u = { .b = route, .len = rlen, .p = 0 };
        while (!bad && (r = wnext(&u)) == 1) {
            if (u.f == 18 && u.w == 2) {
                if (!placed) { bad = blen(out, 18, rod.p ? rod.p : (const uint8_t *)"", rod.n); placed = 1; }
                continue;   // later field-18 copies are folded into the first
            }
            bad = bputs(out, route + u.tstart, u.vend - u.tstart);
        }
        if (!bad && !placed) bad = blen(out, 18, rod.p, rod.n);
    }
    free(v); free(other.p); free(rod.p);
    return bad ? -1 : 0;
}

// Rebuild the whole Response, appending our RoadObjectData to each route.
// *injected = how many objects were added. NULL on any parse error.
static uint8_t *inject_body(const uint8_t *body, size_t blen_, size_t *outlen, int *injected) {
    *injected = 0;
    rc_build.n = 0; rc_main_seen = 0;
    Buf out = {0}; size_t last = 0;
    Walk w = { .b = body, .len = blen_, .p = 0 }; int r;
    while ((r = wnext(&w)) == 1) {
        if (!(((w.f == 2) || (do_alt && w.f == 4)) && w.w == 2)) continue;
        size_t olen; int cnt, tesla_n = 0;
        rc_on = w.f == 2;   // rc_main_seen: set by build_f18 once the main route has a shape
        uint8_t *objs = build_f18(body + w.vstart, w.vend - w.vstart, &olen, &cnt);
        rc_on = 0;
        if (!objs) continue;   // nothing to add to this route
        Buf nr = {0};
        int bad = merge_route(body + w.vstart, w.vend - w.vstart, objs, olen, &nr, &tesla_n)
                || bputs(&out, body + last, w.tstart - last)
                || blen(&out, w.f, nr.p, nr.n);
        free(objs); free(nr.p);
        if (bad) { free(out.p); return NULL; }
        if (tesla_n) logf_("  merged with %d Tesla road object(s)", tesla_n);
        last = w.vend; *injected += cnt;
    }
    if (r < 0) { free(out.p); return NULL; }
    if (bputs(&out, body + last, blen_ - last)) { free(out.p); return NULL; }
    if (*injected == 0) { free(out.p); return NULL; }
    if (!pb_valid(out.p, out.n)) { logf_("  built body fails re-parse, discarded"); free(out.p); return NULL; }
    *outlen = out.n; return out.p;
}

// ------------------------------------------------------------------ symbol resolution

static uint64_t elf_dynsym(const char *path, const char *want, uint64_t *first_load_vaddr) {
    int fd = open(path, O_RDONLY); if (fd < 0) { perror(path); return 0; }
    Elf64_Ehdr eh;
    if (pread(fd, &eh, sizeof eh, 0) != sizeof eh || memcmp(eh.e_ident, ELFMAG, SELFMAG) || eh.e_ident[EI_CLASS] != ELFCLASS64) {
        fprintf(stderr, "%s: not ELF64\n", path); close(fd); return 0;
    }
    *first_load_vaddr = 0;
    for (int i = 0; i < eh.e_phnum; i++) {
        Elf64_Phdr ph; xpread(fd, &ph, sizeof ph, eh.e_phoff + (off_t)i * eh.e_phentsize);
        if (ph.p_type == PT_LOAD && ph.p_offset == 0) { *first_load_vaddr = ph.p_vaddr; break; }
    }
    uint64_t result = 0;
    for (int i = 0; i < eh.e_shnum && !result; i++) {
        Elf64_Shdr sh; xpread(fd, &sh, sizeof sh, eh.e_shoff + (off_t)i * eh.e_shentsize);
        if (sh.sh_type != SHT_DYNSYM) continue;
        Elf64_Shdr st; xpread(fd, &st, sizeof st, eh.e_shoff + (off_t)sh.sh_link * eh.e_shentsize);
        char *strs = malloc(st.sh_size); xpread(fd, strs, st.sh_size, st.sh_offset);
        size_t n = sh.sh_size / sizeof(Elf64_Sym);
        Elf64_Sym *syms = malloc(sh.sh_size); xpread(fd, syms, sh.sh_size, sh.sh_offset);
        for (size_t k = 0; k < n; k++)
            if (syms[k].st_name < st.sh_size && syms[k].st_value && !strcmp(strs + syms[k].st_name, want)) { result = syms[k].st_value; break; }
        free(strs); free(syms);
    }
    close(fd);
    return result;
}

// Load address of the main executable: mapping with offset 0 whose inode matches /proc/pid/exe.
static uint64_t exe_base(void) {
    char p[64]; struct stat sb;
    snprintf(p, sizeof p, "/proc/%d/exe", PID);
    if (stat(p, &sb)) { perror(p); return 0; }
    snprintf(p, sizeof p, "/proc/%d/maps", PID);
    FILE *f = fopen(p, "r"); if (!f) { perror(p); return 0; }
    char line[1024]; uint64_t base = 0;
    while (fgets(line, sizeof line, f)) {
        unsigned long lo, hi, off, ino; char perm[8]; unsigned dmaj, dmin;
        if (sscanf(line, "%lx-%lx %7s %lx %x:%x %lu", &lo, &hi, perm, &off, &dmaj, &dmin, &ino) != 7) continue;
        if (ino == sb.st_ino && off == 0) { base = lo; break; }
    }
    fclose(f);
    return base;
}

// Lowest mapping and its pathname for a mapped file whose path contains needle.
static uint64_t lib_base(const char *needle, char *path_out, size_t pn) {
    char p[64]; snprintf(p, sizeof p, "/proc/%d/maps", PID);
    FILE *f = fopen(p, "r"); if (!f) { perror(p); return 0; }
    char line[1024]; uint64_t base = 0;
    while (fgets(line, sizeof line, f)) {
        unsigned long lo, hi, off, ino; char perm[8]; unsigned dmaj, dmin; int pathpos = 0;
        if (sscanf(line, "%lx-%lx %7s %lx %x:%x %lu %n", &lo, &hi, perm, &off, &dmaj, &dmin, &ino, &pathpos) < 7) continue;
        char *path = line + pathpos; char *nl = strchr(path, '\n'); if (nl) *nl = 0;
        if (!strstr(path, needle)) continue;
        if (base == 0 || lo < base) { base = lo; if (path_out) { strncpy(path_out, path, pn - 1); path_out[pn - 1] = 0; } }
    }
    fclose(f);
    return base;
}

static uint64_t resolve_lib_sym(const char *path, uint64_t base, const char *sym) {
    uint64_t load0 = 0, v = elf_dynsym(path, sym, &load0);
    if (!v) return 0;
    return base - load0 + v;
}

// ------------------------------------------------------------------ dumping

static const char *DIR_ = NULL;
static int ndumps, maxdumps = 20;
static uint64_t nhits;

static uint8_t *pend_buf; static int32_t pend_size; static pid_t pend_tid;
static uint8_t *pend_inj; static size_t pend_inj_len;   // injected body, for optional dump

static double now_ms(void) { struct timespec t; clock_gettime(CLOCK_MONOTONIC, &t); return t.tv_sec * 1e3 + t.tv_nsec / 1e6; }

// Called while the thread is stopped: copy the body into our memory (always,
// so inject mode has it even when not dumping).
static void capture_hit(pid_t tid, const struct user_regs_struct *r) {
    nhits++;
    uint64_t qba = r->rsi, d = 0, data = 0; int32_t size = -1;
    if (rmem(qba, &d, 8) || rmem(d + 8, &size, 4) || rmem(d + 16, &data, 8)) {
        logf_("hit tid=%d: cannot read QByteArray @0x%llx", tid, (unsigned long long)qba); return;
    }
    if (size <= 0 || size > MAX_BODY) { logf_("hit tid=%d: size %d skipped", tid, size); return; }
    uint8_t *buf = malloc((size_t)size);
    if (!buf || rmem(data, buf, (size_t)size)) { logf_("hit tid=%d: read body failed", tid); free(buf); return; }
    pend_buf = buf; pend_size = size; pend_tid = tid;
}

// -R: write the main route's shape (Response.route(2) -> valhalla_route(6) ->
// trip(1) -> legs(3) -> shape(7), one polyline6 line per leg) for the camera
// fetcher. Runs after resume; the file is replaced (tmp + rename) only when the
// shape changed, so repeated traffic updates of the same route write nothing.
static void write_route(const uint8_t *body, size_t blen_) {
    if (!route_path) return;
    Walk w = { .b = body, .len = blen_, .p = 0 }; int r;
    const uint8_t *rt = NULL; size_t rtl = 0;
    while ((r = wnext(&w)) == 1) if (w.f == 2 && w.w == 2) { rt = body + w.vstart; rtl = w.vend - w.vstart; break; }
    if (!rt) return;
    const uint8_t *seg[3] = { rt, NULL, NULL }; size_t segl[3] = { rtl, 0, 0 };
    static const int want[2] = { 6, 1 };
    for (int k = 0; k < 2; k++) {
        Walk v = { .b = seg[k], .len = segl[k], .p = 0 };
        while ((r = wnext(&v)) == 1) if (v.f == want[k] && v.w == 2) { seg[k + 1] = seg[k] + v.vstart; segl[k + 1] = v.vend - v.vstart; break; }
        if (!seg[k + 1]) return;
    }
    Buf out = {0}; uint64_t h = 1469598103934665603ULL; int legs = 0;
    Walk t = { .b = seg[2], .len = segl[2], .p = 0 };
    while ((r = wnext(&t)) == 1) {
        if (t.f != 3 || t.w != 2) continue;
        const uint8_t *lg = seg[2] + t.vstart; size_t lgl = t.vend - t.vstart;
        Walk l = { .b = lg, .len = lgl, .p = 0 }; int lr;
        while ((lr = wnext(&l)) == 1) if (l.f == 7 && l.w == 2) {
            const uint8_t *ps = lg + l.vstart; size_t pl = l.vend - l.vstart; int okp = pl > 0;
            for (size_t i = 0; i < pl; i++) if (ps[i] < 63 || ps[i] > 126) { okp = 0; break; }
            if (!okp) break;
            for (size_t i = 0; i < pl; i++) { h ^= ps[i]; h *= 1099511628211ULL; }
            h ^= '\n'; h *= 1099511628211ULL;
            if (bputs(&out, ps, pl) || bputs(&out, (const uint8_t *)"\n", 1)) { free(out.p); return; }
            legs++; break;
        }
    }
    if (!legs || h == route_hash) { free(out.p); return; }
    char tmp[512], hdr[64];
    snprintf(tmp, sizeof tmp, "%s.tmp", route_path);
    int hn = snprintf(hdr, sizeof hdr, "# id %016llx legs %d\n", (unsigned long long)h, legs);
    int fd = open(tmp, O_WRONLY | O_CREAT | O_TRUNC, 0644);
    int bad = fd < 0 || write(fd, hdr, (size_t)hn) != hn || write(fd, out.p, out.n) != (ssize_t)out.n;
    if (fd >= 0) close(fd);
    if (bad || rename(tmp, route_path)) logf_("route: write %s failed: %s", route_path, strerror(errno));
    else { route_hash = h; logf_("route: new shape %016llx (%d leg(s), %zu B) -> %s", (unsigned long long)h, legs, out.n, route_path); }
    free(out.p);
}

// Called after the thread has been resumed: write the (original) body to a file.
static void save_pending(double stopped_ms) {
    if (!pend_buf) return;
    uint8_t *buf = pend_buf; int32_t size = pend_size; pid_t tid = pend_tid;
    uint8_t *inj = pend_inj; size_t inj_len = pend_inj_len;
    pend_buf = NULL; pend_inj = NULL; pend_inj_len = 0;
    write_route(buf, (size_t)size);
    write_routecams();
    if (!DIR_ || ndumps >= maxdumps) { free(buf); free(inj); return; }
    struct timeval tv; gettimeofday(&tv, NULL);
    long long ms = (long long)tv.tv_sec * 1000 + tv.tv_usec / 1000;
    char path[512];
    snprintf(path, sizeof path, "%s/%lld-%03d.bin", DIR_, ms, ndumps);
    int fd = open(path, O_WRONLY | O_CREAT | O_EXCL, 0600);
    if (fd < 0 || write(fd, buf, (size_t)size) != size) logf_("write %s failed: %s", path, strerror(errno));
    else {
        char hx[3 * 16 + 1] = ""; for (int i = 0; i < 16 && i < size; i++) sprintf(hx + 3 * i, "%02x ", buf[i]);
        logf_("hit tid=%d: %d B -> %s  stopped %.1f ms  head %s", tid, size, path, stopped_ms, hx);
        if (inj) {
            char ip[512]; snprintf(ip, sizeof ip, "%s/%lld-%03d.inj.bin", DIR_, ms, ndumps);
            int ifd = open(ip, O_WRONLY | O_CREAT | O_EXCL, 0600);
            if (ifd >= 0) { if (write(ifd, inj, inj_len) != (ssize_t)inj_len) logf_("write %s failed", ip); else logf_("  injected body -> %s (%zu B)", ip, inj_len); close(ifd); }
        }
        ndumps++;
    }
    if (fd >= 0) close(fd);
    free(buf); free(inj);
}

// ------------------------------------------------------------------ breakpoint handling

static int bp_set(void) { uint8_t cc = 0xCC; if (wmem(ADDR, &cc, 1)) return -1; bp_active = 1; return 0; }
static int bp_clear(void) { if (wmem(ADDR, &ORIG, 1)) return -1; bp_active = 0; return 0; }

// Signals that arrived while a remote call was running. They are NOT delivered
// inside the call (a handler running in the middle of malloc could deadlock or
// longjmp out of it); they are re-raised with tgkill once the thread has been
// resumed normally (flush_deferred), and then pass through the main loop.
#define MAX_DEFER 16
static int defer_sig[MAX_DEFER], ndefer;
static void defer_signal(int sig) {
    for (int i = 0; i < ndefer; i++) if (defer_sig[i] == sig) return;   // standard signals coalesce anyway
    if (ndefer < MAX_DEFER) defer_sig[ndefer++] = sig;
    else logf_("deferred-signal queue full, signal %d dropped", sig);
}
static void flush_deferred(pid_t tid) {
    for (int i = 0; i < ndefer; i++)
        if (syscall(SYS_tgkill, PID, tid, defer_sig[i])) logf_("re-raise signal %d tid=%d: %s", defer_sig[i], tid, strerror(errno));
    ndefer = 0;
}

// Call func(a0,a1,a2) in the target thread and return its result in *ret.
// The int3 at ADDR serves as the return trampoline: the called function
// returns to ADDR, traps, and we read rax. Registers are restored afterwards.
// Requires the breakpoint to be set (it is, during a hit before the step-over).
//
// Once the thread has entered func we never abandon it half-way: rewinding the
// registers out of the middle of malloc would leave the arena lock held and
// deadlock the target on its next allocation. Signals and stops seen meanwhile
// are deferred / resumed over; we only give up if the thread or process dies.
static int remote_call_(pid_t tid, uint64_t func, uint64_t a0, uint64_t a1, uint64_t a2, uint64_t *ret) {
    struct user_regs_struct saved, r;
    if (ptrace(PTRACE_GETREGS, tid, 0, &saved)) return -1;
    r = saved;
    r.rdi = a0; r.rsi = a1; r.rdx = a2; r.rax = 0;
    uint64_t sp = saved.rsp;
    sp -= 256;            // skip the red zone + a little reserve
    sp &= ~0xFULL;        // 16-byte align
    sp -= 8;              // push return address -> rsp%16 == 8 at call entry (SysV)
    uint64_t ra = ADDR;
    if (wmem(sp, &ra, 8)) return -1;
    r.rsp = sp; r.rip = func;
    g_rcall_saved = saved;
    if (ptrace(PTRACE_SETREGS, tid, 0, &r)) return -1;
    g_in_rcall = 1;   // from here a crash handler must finish the call before releasing the thread
    int need_cont = 1;
    for (;;) {
        // The thread is inside func from here on; a failed CONT means it is gone.
        if (need_cont && ptrace(PTRACE_CONT, tid, 0, 0)) { logf_("remote call tid=%d: CONT: %s", tid, strerror(errno)); return -1; }
        need_cont = 1;
        int st;
        if (waitpid(tid, &st, __WALL) < 0) { if (errno == EINTR) { need_cont = 0; continue; } return -1; }
        if (WIFEXITED(st) || WIFSIGNALED(st)) { del_tid(tid); if (tid == PID) proc_gone = 1; return -1; }
        if (!WIFSTOPPED(st)) { need_cont = 0; continue; }
        int ev = st >> 16, sig = WSTOPSIG(st);
        if (ev == 0 && sig == SIGTRAP) {
            struct user_regs_struct c;
            if (ptrace(PTRACE_GETREGS, tid, 0, &c)) return -1;
            if (c.rip == ADDR + 1) { *ret = c.rax; break; }
            // a SIGTRAP that is not our trampoline: hand it back after the call
            logf_("remote call tid=%d: foreign SIGTRAP rip=0x%llx, deferred", tid, (unsigned long long)c.rip);
            defer_signal(SIGTRAP);
        } else if (ev == PTRACE_EVENT_CLONE) {
            unsigned long nt; ptrace(PTRACE_GETEVENTMSG, tid, 0, &nt); add_tid((pid_t)nt);
        } else if (ev == PTRACE_EVENT_EXIT) {
            // thread is being torn down (e.g. exit_group from another thread): nothing to restore
            logf_("remote call tid=%d: thread exiting", tid);
            ptrace(PTRACE_CONT, tid, 0, 0);
            return -1;
        } else if (ev == PTRACE_EVENT_STOP) {
            // group-stop / interrupt while inside func: finish the call first
        } else if (ev == 0 && (sig == SIGSEGV || sig == SIGBUS || sig == SIGILL || sig == SIGFPE)) {
            // synchronous fault inside func: deferring would re-fault forever. Deliver it
            // where it happened (honest crash / crash handler), keep waiting.
            logf_("remote call tid=%d: SIGNAL %d (%s) inside remote call – delivered", tid, sig, strsignal(sig));
            if (ptrace(PTRACE_CONT, tid, 0, sig)) return -1;
            need_cont = 0;
        } else if (ev == 0) {
            defer_signal(sig);   // async signal: deliver after the call, not inside malloc
        }
    }
    if (ptrace(PTRACE_SETREGS, tid, 0, &saved)) return -1;
    return 0;
}
static int remote_call(pid_t tid, uint64_t func, uint64_t a0, uint64_t a1, uint64_t a2, uint64_t *ret) {
    int rc = remote_call_(tid, func, a0, a1, a2, ret);
    g_in_rcall = 0;
    return rc;
}

// Build the enlarged body and splice it into the QByteArray at *rsi.
// Returns 1 if injected, 0 if left untouched (always safe).
static int do_inject(pid_t tid, const struct user_regs_struct *r) {
    if (!pend_buf) return 0;
    if (have_M) { reload_cams(); if (cams_n == 0) { rc_main_seen = 1; rc_commit(0); return 0; } }   // empty list: nothing to do, no log line
    size_t nl; int injected = 0;
    uint8_t *nb = inject_body(pend_buf, (size_t)pend_size, &nl, &injected);
    if (!nb) { if (rc_main_seen) logf_("hit tid=%d: build failed, left untouched", tid); rc_commit(0); return 0; }
    if (injected == 0 || nl > MAX_BODY) { logf_("hit tid=%d: nothing to inject, left untouched", tid); free(nb); rc_commit(0); return 0; }

    uint64_t region = 0;
    if (remote_call(tid, MALLOC, nl + 24, 0, 0, &region) != 0 || region == 0) {
        logf_("hit tid=%d: remote malloc failed, left untouched", tid); free(nb); rc_commit(0); return 0;
    }
    int32_t reff = 2, al = (int32_t)nl, sz = (int32_t)nl;
    uint64_t dp = region + 24;
    uint8_t hdr[24]; memset(hdr, 0, 24);
    memcpy(hdr, &reff, 4); memcpy(hdr + 4, &al, 4); memcpy(hdr + 8, &sz, 4); memcpy(hdr + 16, &dp, 8);
    if (wmem(region, hdr, 24) || wmem(region + 24, nb, nl) || wmem(r->rsi, &region, 8)) {
        logf_("hit tid=%d: writeback failed, left untouched", tid); free(nb); rc_commit(0); return 0;
    }
    logf_("hit tid=%d: INJECTED %d -> %zu B (%d object(s), region 0x%llx)", tid, pend_size, nl, injected, (unsigned long long)region);
    pend_inj = nb; pend_inj_len = nl;   // save_pending writes it when -d is set
    rc_commit(1);
    return 1;
}

// Thread is stopped at ADDR+1 after hitting our int3.
static void handle_hit(pid_t tid, struct user_regs_struct *r) {
    double t0 = now_ms();
    g_hit_tid = tid;
    capture_hit(tid, r);
    if (inject_left > 0) { if (do_inject(tid, r)) inject_left--; }   // breakpoint still set: remote_call uses it
    r->rip = ADDR;
    ptrace(PTRACE_SETREGS, tid, 0, r);
    // Step over the original instruction with the breakpoint removed.
    bp_clear();
    int pending = 0, st;
    for (;;) {
        if (ptrace(PTRACE_SINGLESTEP, tid, 0, 0)) { logf_("singlestep tid=%d: %s", tid, strerror(errno)); break; }
        if (waitpid(tid, &st, __WALL) < 0) { if (errno == EINTR) continue; break; }
        if (WIFEXITED(st) || WIFSIGNALED(st)) { del_tid(tid); tid = 0; break; }
        if (WIFSTOPPED(st) && WSTOPSIG(st) == SIGTRAP && (st >> 16) == 0) break;   // step done
        if (WIFSTOPPED(st) && (st >> 16) == 0) pending = WSTOPSIG(st);              // signal: deliver later
    }
    if (!stop_req) bp_set();
    if (tid) { ptrace(PTRACE_CONT, tid, 0, pending); flush_deferred(tid); }
    else ndefer = 0;
    g_hit_tid = 0;
    save_pending(now_ms() - t0);
}

// ------------------------------------------------------------------ fail-safe

// restore_byte: put the original byte back if, and only if, memory is exactly the
// file's bytes with our int3 in front. 0 = already clean, 1 = int3 removed,
// -1 = read/write failed (e.g. the process is gone), -2 = memory differs: untouched.
// Async-signal-safe (pread/pwrite only).
static int restore_byte(void) {
    uint8_t h[16];
    if (MEMFD < 0 || !ADDR || pread(MEMFD, h, 16, (off_t)ADDR) != 16) return -1;
    if (!memcmp(h, WANT, 16)) { bp_active = 0; return 0; }
    if (h[0] != 0xCC || memcmp(h + 1, WANT + 1, 15)) return -2;
    if (pwrite(MEMFD, WANT, 1, (off_t)ADDR) != 1) return -1;
    bp_active = 0;
    return 1;
}

// tracer_of: TracerPid of pid (0 = none), -1 if pid is gone.
static pid_t tracer_of(pid_t pid) {
    char p[64], b[2048]; snprintf(p, sizeof p, "/proc/%d/status", pid);
    int fd = open(p, O_RDONLY | O_CLOEXEC); if (fd < 0) return -1;
    ssize_t n = read(fd, b, sizeof b - 1); close(fd);
    if (n <= 0) return -1;
    b[n] = 0;
    char *t = strstr(b, "\nTracerPid:");
    return t ? (pid_t)atoi(t + 11) : -1;
}

static void sleep_ms(long ms) { struct timespec ts = { ms / 1000, (ms % 1000) * 1000000L }; nanosleep(&ts, NULL); }
static void say(const char *m) { ssize_t r = write(2, m, strlen(m)); (void)r; }

// Crash handler (navinject itself faulted). Hands the nav thread we hold back in a
// state it can run from, restores the byte, detaches that thread, exits.
static void on_crash(int sig) {
    say("[navinject] FATAL: navinject crashed – restoring the hook and detaching\n");
    pid_t tid = g_hit_tid;
    int held = 0;
    for (int i = 0; tid > 0 && i < 200; i++) {   // at most ~2 s
        struct user_regs_struct r; int st;
        if (ptrace(PTRACE_GETREGS, tid, 0, &r) == 0) {            // the thread is stopped
            if (g_in_rcall) {
                if (r.rip != ADDR + 1) {                            // stopped elsewhere inside malloc:
                    waitpid(tid, &st, __WALL | WNOHANG);            // let the call run to its end
                    ptrace(PTRACE_CONT, tid, 0, 0); sleep_ms(10); continue;
                }
                r = g_rcall_saved; g_in_rcall = 0;                  // call finished: original registers
            }
            if (r.rip == ADDR + 1) r.rip = ADDR;                    // re-run the hooked instruction
            ptrace(PTRACE_SETREGS, tid, 0, &r);
            held = 1;
            break;
        }
        if (!g_in_rcall) break;                                     // running normally: nothing to fix
        waitpid(tid, &st, __WALL | WNOHANG); sleep_ms(10);
    }
    int rb = restore_byte();                                        // before the thread may run again
    if (held) ptrace(PTRACE_DETACH, tid, 0, 0);
    // Other threads may have hit the int3 meanwhile and wait in a trap stop we have
    // not collected: a plain exit would let the kernel resume them with that SIGTRAP
    // at ADDR+1. Collect every pending stop, rewind such threads, swallow our trap,
    // hand any other signal back, detach.
    for (int i = 0; i < ntids; i++) {
        pid_t t = tids[i]; int st;
        if (t == tid || waitpid(t, &st, __WALL | WNOHANG) != t || !WIFSTOPPED(st)) continue;
        int ev = st >> 16, sg = WSTOPSIG(st), deliver = ev ? 0 : sg;
        struct user_regs_struct r;
        if (!ev && sg == SIGTRAP && ptrace(PTRACE_GETREGS, t, 0, &r) == 0 && r.rip == ADDR + 1) {
            r.rip = ADDR; ptrace(PTRACE_SETREGS, t, 0, &r); deliver = 0;
        }
        ptrace(PTRACE_DETACH, t, 0, deliver);
    }
    say(rb >= 0 ? "[navinject] hook site restored\n" : "[navinject] WARNING: could not restore the hook site\n");
    _exit(70 + 0 * sig);
}

static void install_crash_handler(void) {
    static uint8_t altstack[64 * 1024];
    stack_t ss = { .ss_sp = altstack, .ss_size = sizeof altstack, .ss_flags = 0 };
    sigaltstack(&ss, NULL);
    struct sigaction sa = { .sa_handler = on_crash, .sa_flags = SA_ONSTACK | SA_RESETHAND };
    sigfillset(&sa.sa_mask);
    int sigs[] = { SIGSEGV, SIGBUS, SIGILL, SIGFPE, SIGABRT };
    for (size_t i = 0; i < sizeof sigs / sizeof *sigs; i++) sigaction(sigs[i], &sa, NULL);
}

// Guard: survives a SIGKILL of navinject (not of its whole cgroup). A grandchild
// (double fork, so navinject's waitpid(-1) never waits for it) that blocks in
// read() on a pipe whose only write end navinject holds: when navinject ends in
// any way, the kernel closes that end and read() returns EOF. No timer, no
// polling: zero CPU while idle. It then waits for the kernel to detach the
// target and restores the byte if a stale int3 is left. It ignores TERM/INT/HUP
// so a service teardown cannot remove it while navinject still holds the hook.
static void guard_start(void) {
    pid_t parent = getpid();
    int pfd[2];
    if (pipe2(pfd, O_CLOEXEC)) { logf_("guard: pipe: %s (running without guard)", strerror(errno)); return; }
    fflush(stdout); fflush(stderr);
    pid_t a = fork();
    if (a < 0) { logf_("guard: fork failed: %s (running without guard)", strerror(errno)); close(pfd[0]); close(pfd[1]); return; }
    if (a > 0) {
        close(pfd[0]);                       // navinject keeps only the write end, never writes to it
        int st; while (waitpid(a, &st, 0) < 0 && errno == EINTR) {}
        return;
    }
    if (fork() != 0) _exit(0);               // intermediate: the guard is reparented
    close(pfd[1]);
    prctl(PR_SET_NAME, "nj-guard", 0, 0, 0);
    signal(SIGTERM, SIG_IGN); signal(SIGINT, SIG_IGN); signal(SIGHUP, SIG_IGN); signal(SIGALRM, SIG_IGN);
    char c; while (read(pfd[0], &c, 1) != 0 && errno == EINTR) {}
    // The kernel closes navinject's files before it detaches the tracees, so the
    // target may still show navinject as tracer here. That tracer is dead: the byte
    // is put back at once (a nav call meanwhile would hit a tracer-less int3), and
    // once more after the detach. Another tracer (a new navinject) is left alone.
    pid_t t = tracer_of(PID);
    int rb = (t == parent || t == 0) ? restore_byte() : 0;
    for (int i = 0; i < 400 && t == parent; i++) { sleep_ms(5); t = tracer_of(PID); }
    if (t == 0) { int r2 = restore_byte(); if (r2 != 0) rb = r2; }
    if (rb == 1) logf_("guard: navinject %d ended without detaching – stale int3 removed", parent);
    else if (rb == -2) logf_("guard: navinject %d ended; hook site differs from the file, not touched", parent);
    fflush(stderr);
    _exit(0);
}

// -r: make the hook site safe after an unclean end. See the header.
static int repair(void) {
    pid_t t = tracer_of(PID);
    if (t < 0) { logf_("repair: pid %d is gone – nothing to do", PID); return 0; }
    if (t > 0) {
        char e[64], x[512] = ""; snprintf(e, sizeof e, "/proc/%d/exe", t);
        ssize_t n = readlink(e, x, sizeof x - 1); if (n > 0) x[n] = 0;
        const char *b = strrchr(x, '/'); b = b ? b + 1 : x;
        if (strncmp(b, "navinject", 9)) { logf_("repair: pid %d is traced by %d (%s) – not ours, not touched", PID, t, x); return 4; }
        // only a navinject of THIS package (same directory as this binary): another package's
        // navinject is its supervisor's business, not ours
        char me[512] = ""; ssize_t mn = readlink("/proc/self/exe", me, sizeof me - 1); if (mn > 0) me[mn] = 0;
        const char *ms = strrchr(me, '/');
        if (!ms || (size_t)(ms - me) != (size_t)(b - 1 - x) || strncmp(me, x, (size_t)(ms - me))) {
            logf_("repair: pid %d is held by another package's navinject %d (%s) – not touched", PID, t, x); return 4;
        }
        logf_("repair: stale navinject %d still holds pid %d -> TERM, waiting for its clean detach", t, PID);
        kill(t, SIGTERM);
        for (int i = 0; i < 300 && (t = tracer_of(PID)) > 0; i++) sleep_ms(100);
        if (t > 0) { logf_("repair: navinject %d still attached after 30 s – not touched", t); return 4; }
        if (t < 0) { logf_("repair: pid %d is gone – nothing to do", PID); return 0; }
    }
    switch (restore_byte()) {
        case 0:  logf_("repair: hook site clean"); return 0;
        case 1:  logf_("repair: stale int3 found and removed – hook site restored"); return 0;
        case -2: logf_("repair: hook site differs from the file – not touched"); return 5;
        default: logf_("repair: cannot read/write pid %d memory: %s", PID, strerror(errno)); return 1;
    }
}

// ------------------------------------------------------------------ attach / detach

static int seize_all(void) {
    char p[64]; snprintf(p, sizeof p, "/proc/%d/task", PID);
    int added;
    do {
        added = 0;
        DIR *d = opendir(p); if (!d) { perror(p); return -1; }
        struct dirent *e;
        while ((e = readdir(d))) {
            pid_t t = atoi(e->d_name); if (t <= 0 || has_tid(t)) continue;
            if (ptrace(PTRACE_SEIZE, t, 0, PTRACE_O_TRACECLONE | PTRACE_O_TRACEEXIT) == 0) { add_tid(t); added++; }
            else if (errno != ESRCH) { logf_("seize %d: %s", t, strerror(errno)); closedir(d); return -1; }
        }
        closedir(d);
    } while (added);
    return 0;
}

static void detach_all(void) {
    for (int i = 0; i < 3 && bp_active && bp_clear(); i++) usleep(10000);
    if (bp_active) {
        if (proc_gone) logf_("process gone – nothing to restore");
        else logf_("WARNING: could not restore original byte!");
    }
    for (int i = 0; i < ntids; i++) ptrace(PTRACE_INTERRUPT, tids[i], 0, 0);
    while (ntids > 0) {
        int st; pid_t t = waitpid(-1, &st, __WALL);
        if (t < 0) { if (errno == EINTR) continue; break; }
        if (WIFEXITED(st) || WIFSIGNALED(st)) { del_tid(t); continue; }
        if (!WIFSTOPPED(st)) continue;
        int ev = st >> 16, sig = WSTOPSIG(st), deliver = 0;
        if (ev == PTRACE_EVENT_CLONE) {
            unsigned long nt; ptrace(PTRACE_GETEVENTMSG, t, 0, &nt);
            add_tid((pid_t)nt); ptrace(PTRACE_INTERRUPT, (pid_t)nt, 0, 0);
        } else if (ev == 0 && sig == SIGTRAP) {
            struct user_regs_struct r;
            if (!ptrace(PTRACE_GETREGS, t, 0, &r) && r.rip == ADDR + 1) { r.rip = ADDR; ptrace(PTRACE_SETREGS, t, 0, &r); }
            else deliver = sig;
        } else if (ev == 0) deliver = sig;
        add_tid(t);
        if (ptrace(PTRACE_DETACH, t, 0, deliver) == 0 || errno == ESRCH) del_tid(t);
    }
    logf_("detached; %llu hits, %d dumps", (unsigned long long)nhits, ndumps);
}

static void on_sig(int s) { (void)s; stop_req = 1; }

// Load a camera list: "lat lon [type] [limit] [id] [dir]" per line; dir = the
// traffic the camera measures: "to:lat,lon", "from:lat,lon" or "dir:deg"
// (missing = both directions).
static int cams_cap;
static int load_cams(const char *path) {
    cams_n = 0;
    FILE *f = fopen(path, "r"); if (!f) { if (errno == ENOENT) return 0; perror(path); return -1; }
    char line[256]; int cap = cams_cap;
    while (fgets(line, sizeof line, f)) {
        double la, lo; int ty = 5, li = 0; char id[48] = "", dtok[64] = "";
        int nf = sscanf(line, "%lf %lf %d %d %47s %63s", &la, &lo, &ty, &li, id, dtok);
        if (nf < 2) continue;
        if (cams_n >= cap) { cap = cap ? cap * 2 : 64; Cam *q = realloc(cams, cap * sizeof(Cam)); if (!q) { fclose(f); return -1; } cams = q; cams_cap = cap; }
        cams[cams_n].lat = la; cams[cams_n].lon = lo;
        cams[cams_n].type = ty > 0 ? ty : 5; cams[cams_n].limit = li;
        Cam *cm = &cams[cams_n]; double a, b; int d;
        cm->dkind = 0;
        if (nf >= 6) {
            if (sscanf(dtok, "to:%lf,%lf", &a, &b) == 2 && fabs(a) <= 90 && fabs(b) <= 180) { cm->dkind = 't'; cm->dlat = a; cm->dlon = b; }
            else if (sscanf(dtok, "from:%lf,%lf", &a, &b) == 2 && fabs(a) <= 90 && fabs(b) <= 180) { cm->dkind = 'f'; cm->dlat = a; cm->dlon = b; }
            else if (sscanf(dtok, "dir:%d", &d) == 1 && d >= 0 && d < 360) { cm->dkind = 'c'; cm->ddeg = d; }
        }
        snprintf(cams[cams_n].id, sizeof cams[cams_n].id, "%s", id[0] ? id : "blz");
        cams_n++;
    }
    fclose(f);
    return cams_n;
}

// -M is live: the list is re-read at a hit only when the file changed. stat()
// on tmpfs is microseconds; a missing file is an empty list.
static int same_st(const struct stat *a, const struct stat *b) {
    return a->st_ino == b->st_ino && a->st_size == b->st_size &&
           a->st_mtim.tv_sec == b->st_mtim.tv_sec && a->st_mtim.tv_nsec == b->st_mtim.tv_nsec;
}
static void reload_cams(void) {
    if (!cams_path) return;
    struct stat st; int ok = stat(cams_path, &st) == 0;
    if (ok == cams_st_ok && (!ok || same_st(&st, &cams_st))) return;
    cams_st_ok = ok; if (ok) cams_st = st;
    int prev = cams_n;
    if (load_cams(cams_path) < 0) cams_n = 0;
    if (cams_n > 1) qsort(cams, cams_n, sizeof(Cam), cam_cmp_lat);
    logf_("camera list reloaded: %d -> %d", prev, cams_n);
}

// ------------------------------------------------------------------ main

int main(int argc, char **argv) {
    const char *sym = DEFAULT_SYM; uint64_t forced_off = 0; int dry = 0, timeout = 600, c, repair_mode = 0;
    // one write() per log line instead of three (stderr is unbuffered by default; a line is flushed at '\n')
    static char errbuf[1024]; setvbuf(stderr, errbuf, _IOLBF, sizeof errbuf);
    while ((c = getopt(argc, argv, "p:d:m:t:s:o:j:AL:I:C:T:F:M:R:O:S:nr")) != -1) switch (c) {
        case 'p': PID = atoi(optarg); break;
        case 'd': DIR_ = optarg; break;
        case 'm': maxdumps = atoi(optarg); break;
        case 't': timeout = atoi(optarg); break;
        case 's': sym = optarg; break;
        case 'o': forced_off = strtoull(optarg, NULL, 16); break;
        case 'j': inject_left = atoi(optarg); break;
        case 'A': do_alt = 1; break;
        case 'L': inj_limit = atoi(optarg); break;
        case 'I': inj_id = optarg; break;
        case 'C': inj_cam = optarg; break;
        case 'T': inj_type = atoi(optarg); break;
        case 'F': free_frac = atof(optarg); if (free_frac < 0 || free_frac > 1) free_frac = 0.5; break;
        case 'M': have_M = 1; cams_path = optarg; break;
        case 'R': route_path = optarg; break;
        case 'O': rcams_path = optarg; break;
        case 'S': snap_m = atof(optarg); if (snap_m <= 0) snap_m = 200.0; break;
        case 'n': dry = 1; break;
        case 'r': repair_mode = 1; break;
        default: goto usage;
    }
    if (repair_mode) { dry = 0; inject_left = 0; DIR_ = NULL; cams_path = NULL; route_path = NULL; rcams_path = NULL; }
    if (PID <= 0 || (!dry && !repair_mode && !DIR_ && inject_left == 0)) {
usage:
        fprintf(stderr,
            "usage: %s -p pid (-n | -r | -d dumpdir | -j N) [-m maxdumps] [-t seconds]\n"
            "          [-A] [-L limit] [-I id] [-C camid] [-T type] [-F frac]\n"
            "          [-M camfile] [-S snap_m] [-s symbol] [-o hexoffset]\n"
            "  -r   repair: end a stale navinject on pid, remove a stale int3 (nothing else is touched)\n"
            "  -j N inject into the first N responses (0 = log only)\n"
            "  -F   free-placement fraction along the route shape when no object to anchor to (default 0.5)\n"
            "  -M   camera list (\"lat lon [type] [limit] [id] [dir]\" per line); each snapped onto the route,\n"
            "       skipped where the route runs against dir (to:lat,lon | from:lat,lon | dir:deg)\n"
            "  -S   snap radius in metres for -M cameras (default 200)\n"
            "  -R   write the main route shape (polyline6 per leg) to this file when it changes\n"
            "  -O   write the cameras injected into the main route (\"lat lon type limit id\") when they change\n"
            "       (-M is re-read at a hit whenever the file changed; missing = empty list)\n", argv[0]);
        return 2;
    }
    if (cams_path) {   // snap_cams binary-searches by lat; reload_cams sorts
        struct stat st; cams_st_ok = stat(cams_path, &st) == 0; if (cams_st_ok) cams_st = st;
        if (load_cams(cams_path) < 0) return 1;
        if (cams_n > 1) qsort(cams, cams_n, sizeof(Cam), cam_cmp_lat);
    }

    char exe[64]; snprintf(exe, sizeof exe, "/proc/%d/exe", PID);
    uint64_t load0 = 0, symv = forced_off ? forced_off : elf_dynsym(exe, sym, &load0);
    if (!symv) { fprintf(stderr, "symbol %s not found\n", sym); return 1; }
    uint64_t base = exe_base();
    if (!base) { fprintf(stderr, "executable mapping not found\n"); return 1; }
    ADDR = base - load0 + symv;

    // Expected bytes from the file vs. bytes in memory.
    uint8_t want[16], have[16];
    int efd = open(exe, O_RDONLY); off_t foff = -1;
    {
        Elf64_Ehdr eh; xpread(efd, &eh, sizeof eh, 0);
        for (int i = 0; i < eh.e_phnum; i++) {
            Elf64_Phdr ph; xpread(efd, &ph, sizeof ph, eh.e_phoff + (off_t)i * eh.e_phentsize);
            if (ph.p_type == PT_LOAD && symv >= ph.p_vaddr && symv < ph.p_vaddr + ph.p_filesz) { foff = (off_t)(symv - ph.p_vaddr + ph.p_offset); break; }
        }
    }
    if (foff < 0 || pread(efd, want, 16, foff) != 16) { fprintf(stderr, "cannot read symbol bytes from file\n"); return 1; }
    close(efd);
    memcpy(WANT, want, 16);
    if (repair_mode) {
        char mp[64]; snprintf(mp, sizeof mp, "/proc/%d/mem", PID);
        MEMFD = open(mp, O_RDWR | O_CLOEXEC);
        if (MEMFD < 0) { logf_("repair: %s: %s", mp, strerror(errno)); return 1; }
        return repair();
    }

    // Resolve libc malloc for inject mode.
    if (inject_left > 0) {
        char libpath[512] = "";
        uint64_t libc = lib_base("libc", libpath, sizeof libpath);
        if (!libc) { fprintf(stderr, "libc mapping not found (inject mode)\n"); return 1; }
        MALLOC = resolve_lib_sym(libpath, libc, "malloc");
        if (!MALLOC) { fprintf(stderr, "malloc not found in %s\n", libpath); return 1; }
        if (have_M)
            printf("inject: %s malloc @ 0x%llx; %d cameras from list, snap %.0f m, routes=%s, first %d response(s)\n",
                   libpath, (unsigned long long)MALLOC, cams_n, snap_m, do_alt ? "route+alt" : "route", inject_left);
        else
            printf("inject: %s malloc @ 0x%llx; object type=%d cat=%d limit=%d id=\"%s\" cam=\"%s\" routes=%s, first %d response(s)\n",
                   libpath, (unsigned long long)MALLOC, inj_type, inj_cat, inj_limit, inj_id, inj_cam, do_alt ? "route+alt" : "route", inject_left);
    }

    char mp[64]; snprintf(mp, sizeof mp, "/proc/%d/mem", PID);
    MEMFD = open(mp, dry ? O_RDONLY : O_RDWR);
    if (MEMFD < 0 || rmem(ADDR, have, 16)) { fprintf(stderr, "%s: %s\n", mp, strerror(errno)); return 1; }

    printf("pid %d  base 0x%llx  %s @ 0x%llx (file 0x%llx)\n", PID, (unsigned long long)base, sym,
           (unsigned long long)ADDR, (unsigned long long)foff);
    printf("file  : "); for (int i = 0; i < 16; i++) printf("%02x ", want[i]); printf("\n");
    printf("memory: "); for (int i = 0; i < 16; i++) printf("%02x ", have[i]); printf("\n");
    if (memcmp(want, have, 16)) {
        int stale = have[0] == 0xCC && !memcmp(want + 1, have + 1, 15);
        fprintf(stderr, stale ? "breakpoint already present (other tracer / stale run?) – abort, run -r\n"
                              : "memory differs from file – abort\n");
        return stale ? 6 : 5;
    }
    fflush(stdout);
    if (dry) { printf("dry run OK – nothing attached, nothing written\n"); return 0; }
    ORIG = have[0];

    if (DIR_ && mkdir(DIR_, 0700) && errno != EEXIST) { perror(DIR_); return 1; }

    struct sigaction sa = { .sa_handler = on_sig };   // no SA_RESTART: waitpid returns EINTR
    sigaction(SIGINT, &sa, NULL); sigaction(SIGTERM, &sa, NULL); sigaction(SIGALRM, &sa, NULL);
    sigaction(SIGHUP, &sa, NULL);
    signal(SIGPIPE, SIG_IGN);
    install_crash_handler();
    guard_start();
    alarm((unsigned)timeout);

    if (seize_all()) { detach_all(); return 1; }
    if (bp_set()) { logf_("cannot write breakpoint: %s", strerror(errno)); detach_all(); return 1; }
    logf_("attached to %d threads, breakpoint set, timeout %d s, inject %d, max %d dumps", ntids, timeout, inject_left, maxdumps);

    while (!stop_req && ntids > 0) {
        int st; pid_t t = waitpid(-1, &st, __WALL);
        if (t < 0) { if (errno == EINTR) continue; logf_("waitpid: %s", strerror(errno)); break; }
        if (WIFEXITED(st) || WIFSIGNALED(st)) {
            del_tid(t);
            if (t == PID) {
                if (WIFSIGNALED(st)) logf_("process killed by signal %d (%s)", WTERMSIG(st), strsignal(WTERMSIG(st)));
                else logf_("process exited with code %d", WEXITSTATUS(st));
                ntids = 0; proc_gone = 1;
            }
            continue;
        }
        if (!WIFSTOPPED(st)) continue;
        add_tid(t);
        int ev = st >> 16, sig = WSTOPSIG(st);
        if (ev == PTRACE_EVENT_CLONE) {
            unsigned long nt; ptrace(PTRACE_GETEVENTMSG, t, 0, &nt); add_tid((pid_t)nt);
            ptrace(PTRACE_CONT, t, 0, 0);
        } else if (ev == PTRACE_EVENT_EXIT) {
            unsigned long es = 0; ptrace(PTRACE_GETEVENTMSG, t, 0, &es);
            int xs = (int)es;
            if (WIFSIGNALED(xs)) {
                int ts = WTERMSIG(xs);
                if (ts == SIGSEGV || ts == SIGBUS || ts == SIGILL || ts == SIGFPE || ts == SIGABRT || ts == SIGTRAP || ts == SIGSYS)
                    target_crash_sig = ts;
            }
            if (t == PID || WIFSIGNALED(xs)) {
                struct user_regs_struct r; ptrace(PTRACE_GETREGS, t, 0, &r);
                if (WIFSIGNALED(xs)) logf_("EXIT tid=%d by signal %d (%s) rip=0x%llx (hook+0x%llx)", t, WTERMSIG(xs), strsignal(WTERMSIG(xs)),
                                           (unsigned long long)r.rip, (unsigned long long)(r.rip - ADDR));
                else logf_("EXIT tid=%d code %d rip=0x%llx", t, WEXITSTATUS(xs), (unsigned long long)r.rip);
            }
            ptrace(PTRACE_CONT, t, 0, 0);
        } else if (ev == PTRACE_EVENT_STOP) {
            if (sig == SIGSTOP || sig == SIGTSTP || sig == SIGTTIN || sig == SIGTTOU) ptrace(PTRACE_LISTEN, t, 0, 0);
            else ptrace(PTRACE_CONT, t, 0, 0);
        } else if (ev == 0 && sig == SIGTRAP) {
            struct user_regs_struct r;
            if (!ptrace(PTRACE_GETREGS, t, 0, &r) && r.rip == ADDR + 1) handle_hit(t, &r);
            else { logf_("foreign SIGTRAP tid=%d rip=0x%llx – passed through", t, (unsigned long long)r.rip); ptrace(PTRACE_CONT, t, 0, SIGTRAP); }
        } else {
            if (ev == 0 && (sig == SIGSEGV || sig == SIGBUS || sig == SIGILL || sig == SIGFPE || sig == SIGABRT || sig == SIGSYS)) {
                struct user_regs_struct r; ptrace(PTRACE_GETREGS, t, 0, &r);
                logf_("SIGNAL %d (%s) tid=%d rip=0x%llx (hook+0x%llx) – passed through", sig, strsignal(sig), t,
                      (unsigned long long)r.rip, (unsigned long long)(r.rip - ADDR));
            }
            ptrace(PTRACE_CONT, t, 0, ev ? 0 : sig);   // pass real signals through unchanged
        }
        if (DIR_ && ndumps >= maxdumps && inject_left == 0) { logf_("max dumps reached"); stop_req = 1; }
    }
    detach_all();
    if (target_crash_sig) logf_("target died of signal %d (%s) while attached", target_crash_sig, strsignal(target_crash_sig));
    return target_crash_sig ? 3 : 0;
}
