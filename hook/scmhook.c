// scmhook - Speed Cam Map in-process injector for QtCarTMServer (LD_PRELOAD, no ptrace).
//
// TMNavServiceTask::processResponse(const QByteArray&) parses every nav response with
// google::protobuf::MessageLite::ParseFromArray(data, size), called through the PLT. This
// library interposes that one function. When the message being parsed is a
// navigationservice::Response (vptr == _ZTVN17navigationservice8ResponseE + 16), the body is
// rebuilt with navinject's own code (inject_body: cameras snapped onto the route, merged into
// road_object_data) and the rebuilt copy is parsed instead. Every other parse goes straight
// through. Nothing in the process is patched, nothing is traced.
//
// Files (all in /tmp/scm, which the TMServer sandbox shares with the host):
//   cameras.txt   in   camfetch's list ("lat lon type limit id [dir]"), re-read when it changed
//   route.txt     out  main route shape (polyline6 per leg) for camfetch, only on change
//   routecams.txt out  the cameras actually injected into the main route, only on change
//   off           in   present: pass everything through untouched (live kill switch)
//   noinject      in   present: route.txt and routecams.txt as usual, but the map gets the original response
//                      (start.sh creates it when /var/lib/scm-root/nodraw exists; default: the hook draws)
//   busy          --   exists only while our code runs; found at start = we crashed the
//                      process last time -> stay off until someone deletes it
// Failure modes: a rebuild error, an empty list or a rejected rebuilt body -> the original
// body is parsed, exactly as without the hook.
//
// Build: gcc -O2 -fPIC -shared -Wall -o libscmhook.so scmhook.c -ldl -lm -lpthread
#define main navinject_main_unused
#include "navinject_core.c"
#undef main
#include <dlfcn.h>
#include <pthread.h>
#include <stdbool.h>
#include <limits.h>

#define PFA_SYM "_ZN6google8protobuf11MessageLite14ParseFromArrayEPKvi"
#define RESP_VT "_ZTVN17navigationservice8ResponseE"
#ifndef SCM_DIR
#define SCM_DIR "/tmp/scm"
#endif

typedef bool (*pfa_t)(void *, const void *, int);
static pfa_t real_pfa;
static void *resp_vptr;
static int hook_on;
static pthread_mutex_t mu = PTHREAD_MUTEX_INITIALIZER;

static pfa_t get_real(void) {
    if (!real_pfa) real_pfa = (pfa_t)dlsym(RTLD_NEXT, PFA_SYM);
    return real_pfa;
}

__attribute__((constructor)) static void scm_init(void) {
    char exe[512]; ssize_t n = readlink("/proc/self/exe", exe, sizeof exe - 1);
    if (n <= 0) return;
    exe[n] = 0;
    const char *want = getenv("SCMHOOK_EXE"); if (!want || !*want) want = "/QtCarTMServer";
    size_t wl = strlen(want);
    if ((size_t)n < wl || strcmp(exe + n - wl, want)) return;   // only the nav server
    void *vt = dlsym(RTLD_DEFAULT, RESP_VT);
    if (!get_real() || !vt) { logf_("scmhook: %s missing, inactive", vt ? PFA_SYM : RESP_VT); return; }
    resp_vptr = (char *)vt + 16;
    have_M = 1; snap_m = 120.0;
    cams_path = SCM_DIR "/cameras.txt"; route_path = SCM_DIR "/route.txt"; rcams_path = SCM_DIR "/routecams.txt";
    if (access(SCM_DIR "/busy", F_OK) == 0) { logf_("scmhook: crashed inside the injection last time (" SCM_DIR "/busy) -> off"); return; }
    hook_on = 1;
    logf_("scmhook: active in pid %d", (int)getpid());
}

bool scm_pfa(void *self, const void *data, int size) __asm__(PFA_SYM);
__attribute__((visibility("default"))) bool scm_pfa(void *self, const void *data, int size) {
    pfa_t real = get_real();
    if (!real) return false;
    if (!hook_on || !self || !data || *(void **)self != resp_vptr || size <= 0 || size > MAX_BODY ||
        access(SCM_DIR "/off", F_OK) == 0)
        return real(self, data, size);
    uint8_t *nb = NULL; size_t nl = 0; int injected = 0;
    pthread_mutex_lock(&mu);
    int bf = open(SCM_DIR "/busy", O_WRONLY | O_CREAT | O_CLOEXEC, 0644); if (bf >= 0) close(bf);
    reload_cams();
    if (cams_n > 0) {
        nb = inject_body((const uint8_t *)data, (size_t)size, &nl, &injected);
        if (!nb && rc_main_seen) logf_("scmhook: build failed, left untouched");
        if (nb && (injected == 0 || nl > INT_MAX)) { free(nb); nb = NULL; }
    } else rc_main_seen = 1;
    rc_commit(nb != NULL);
    write_route((const uint8_t *)data, (size_t)size);
    write_routecams();
    unlink(SCM_DIR "/busy");
    if (nb && access(SCM_DIR "/noinject", F_OK) == 0) { free(nb); nb = NULL; }   // read-only: nothing drawn
    pthread_mutex_unlock(&mu);
    if (!nb) return real(self, data, size);
    bool ok = real(self, nb, (int)nl);
    if (ok) logf_("scmhook: INJECTED %d -> %zu B (%d object(s))", size, nl, injected);
    else { logf_("scmhook: rebuilt body rejected, original parsed"); ok = real(self, data, size); }
    free(nb);
    return ok;
}
