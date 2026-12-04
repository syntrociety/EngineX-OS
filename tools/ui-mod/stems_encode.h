/* stems_encode.h: #197 whole-job Stems. Included once by engine_ui_hook.c; tested by test_stems_encode.c.
 *
 * Stock: RenderStemsJob (thread "StemRender") feeds the stems-processor child 1024 frames at a time and
 * AAC-encodes the 8 planes the child returns in ffmpegFileWriter (FFmpeg 4.4 native "aac", layout 0x737,
 * 640 kb/s, default options), then encrypts each packet and writes the MP4. On a deck that encode is about
 * 5.9 ms of every ~8 ms block. When our child's renderer already encoded the same planes with Engine's
 * settings, this module answers Engine's avcodec_send_frame / avcodec_receive_packet for that one encoder with
 * the renderer's packets. Engine still muxes, encrypts and places the file; this module never sees those bytes.
 *
 * Engine's writer alternates one send with one receive (EAGAIN after the first frame, then one packet per
 * frame; after the NULL flush it receives once and frees the encoder), and sends whole 1024-frame frames only. So the answer to every receive must be
 * exactly the packet Engine's encoder would give then: this module waits for it, and never answers EAGAIN in
 * the middle of a stream.
 *
 * Only one context qualifies: the native AAC encoder, 8 channels, layout 0x737, 640000 b/s, frame size 1024,
 * Engine's FFmpeg 4.4 octagonal PCE in its extradata, opened on the StemRender thread, with libavcodec
 * 58.134.100 and libavutil 56.70.100 loaded. Every other context and call is passed straight through. Audio
 * threads never call any of this.
 *
 * Safety: Engine's frames are kept until the packets that cover them are handed out. Before the first packet,
 * Engine's own decoder decodes the renderer's packets over a window the child sent ahead (the exact planes
 * Engine is about to encode) and each active plane, and each stereo stem's side signal, must match. On any
 * doubt (no session, no window, a malformed or out-of-order packet, a failed check, a timeout, a different
 * frame count at the end, a memory bound), Engine's real encoder encodes everything not yet covered.
 *
 * Child messages (one per SOCK_SEQPACKET datagram, little-endian; tools/stems/worker.py writes S/P/E, the
 * deck child writes W):
 *   'S' u8 version(1) u16 0 | u32 rate | u32 channels(8) | u32 layout(0x737) | u32 bit_rate(640000)
 *       | u32 frame_size(1024) | u32 padding(1024) | char contract[12] "ff44-oct8"
 *   'P' u8 0 u16 0 | u32 size | i64 pts (first frame = 0, first packet -1024) | i64 duration | size bytes
 *   'E' u8 ok u16 0 | u32 0 | u64 frames encoded
 *   'W' u8 last u16 0 | u32 frames in this message | u64 first frame | frames x 8 float32 (frame-major)
 * Replies to the child: "V" (checked, Engine gets the renderer's packets) or "F<reason>". */
#ifndef ENGINEX_STEMS_ENCODE_H
#define ENGINEX_STEMS_ENCODE_H
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <pthread.h>
#include <stdarg.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/syscall.h>
#include <sys/un.h>
#include <time.h>
#include <unistd.h>

/* The includer provides se_allowed(): 1 when this process may substitute (Engine, feature on). */
static int se_allowed(void);

/* FFmpeg 4.4 ABI (libavcodec 58.134.100, libavutil 56.70.100); test_stems_encode.c checks these against the
 * real headers. Another FFmpeg build disables the module (se_api_init). */
#if defined(__aarch64__) || defined(__x86_64__)
enum { SE_F_EXT = 96, SE_F_NB = 112, SE_F_PTS = 136,
       SE_P_PTS = 8, SE_P_DTS = 16, SE_P_DATA = 24, SE_P_SIZE = 32, SE_P_FLAGS = 40, SE_P_DUR = 64,
       SE_PAR_EXTRA = 16, SE_PAR_EXTRA_SIZE = 24, SE_ABI = 1 };
#elif defined(__arm__) && defined(__ARM_EABI__)
enum { SE_F_EXT = 64, SE_F_NB = 76, SE_F_PTS = 104,
       SE_P_PTS = 8, SE_P_DTS = 16, SE_P_DATA = 24, SE_P_SIZE = 28, SE_P_FLAGS = 36, SE_P_DUR = 48,
       SE_PAR_EXTRA = 12, SE_PAR_EXTRA_SIZE = 16, SE_ABI = 1 };
#else
enum { SE_ABI = 0 };
#endif
#define SE_AT(p, off, type) (*(type *)((char *)(p) + (off)))
#define SE_EAGAIN (-EAGAIN)
#define SE_EOF (-0x20464f45) /* AVERROR_EOF */
#define SE_EINVAL (-EINVAL)
#define SE_ID_AAC 0x15002
#define SE_LAYOUT 0x737
#define SE_FRAME 1024
#define SE_PADDING 1024
#define SE_LAVC 0x3a8664  /* 58.134.100 */
#define SE_LAVU 0x384664  /* 56.70.100 */

/* Bounds and waits; test_stems_encode.c shortens the waits. */
static size_t se_max_retained = 2u << 20;  /* Engine frames kept for a take-over (a handful in practice) */
static size_t se_max_queued = 8u << 20;    /* renderer packets kept ahead of Engine (minutes of audio) */
/* The renderer writes each reply's packets right after its stems, so by the time Engine asks for a packet its stems
 * have arrived: a packet still missing after a few seconds means the renderer stalled (round 3, first deck run: a
 * Mac short of memory froze near the end and Engine sat 20 s at 97%). Engine then encodes the rest itself. */
static int se_wait_packet_ms = 3000;       /* for the packet Engine asks for next */
static int se_wait_end_ms = 3000;          /* for the end record once Engine flushed */
static int se_wait_window_ms = 20000;      /* at the first frame, for the check window (the deck child bounds it) */
enum { SE_WARM = 3 };                      /* frames the real encoder sees before a mid-stream take-over */

struct se_api {
    unsigned (*avcodec_version)(void);
    unsigned (*avutil_version)(void);
    void *(*avcodec_find_encoder)(int);
    void *(*avcodec_find_decoder)(int);
    void *(*avcodec_alloc_context3)(const void *);
    void *(*avcodec_parameters_alloc)(void);
    void (*avcodec_parameters_free)(void **);
    int (*avcodec_parameters_from_context)(void *, const void *);
    int (*avcodec_parameters_to_context)(void *, const void *);
    int (*avcodec_send_packet)(void *, const void *);
    int (*avcodec_receive_frame)(void *, void *);
    void *(*av_packet_alloc)(void);
    void (*av_packet_free)(void **);
    void (*av_packet_unref)(void *);
    void (*av_packet_move_ref)(void *, void *);
    int (*av_new_packet)(void *, int);
    void *(*av_frame_alloc)(void);
    void (*av_frame_free)(void **);
    int (*av_frame_ref)(void *, const void *);
    int (*av_frame_make_writable)(void *);
    int (*av_opt_get_int)(void *, const char *, int, int64_t *);
    /* the real entry points (the hook's own exports are these names) */
    int (*open2)(void *, const void *, void **);
    int (*send_frame)(void *, const void *);
    int (*receive_packet)(void *, void *);
    void (*free_context)(void **);
    void *aac_encoder, *aac_decoder;
};
static struct se_api se;
static int se_api_state; /* 0 not tried, 1 ready, -1 unusable */

static void se_log(const char *fmt, ...) {
    char line[240];
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(line, sizeof line, fmt, ap);
    va_end(ap);
    fprintf(stderr, "engine-ui-hook: stems-encode: %s\n", line);
}

/* real_* come from the caller (RTLD_NEXT in the hook); the rest are looked up by name once. */
static int se_api_init(void *real_open2, void *real_send, void *real_recv, void *real_free) {
    if (se_api_state) return se_api_state > 0;
    se_api_state = -1;
    if (!SE_ABI) return 0;
    struct { void **slot; const char *name; } names[] = {
        {(void **)&se.avcodec_version, "avcodec_version"}, {(void **)&se.avutil_version, "avutil_version"},
        {(void **)&se.avcodec_find_encoder, "avcodec_find_encoder"},
        {(void **)&se.avcodec_find_decoder, "avcodec_find_decoder"},
        {(void **)&se.avcodec_alloc_context3, "avcodec_alloc_context3"},
        {(void **)&se.avcodec_parameters_alloc, "avcodec_parameters_alloc"},
        {(void **)&se.avcodec_parameters_free, "avcodec_parameters_free"},
        {(void **)&se.avcodec_parameters_from_context, "avcodec_parameters_from_context"},
        {(void **)&se.avcodec_parameters_to_context, "avcodec_parameters_to_context"},
        {(void **)&se.avcodec_send_packet, "avcodec_send_packet"},
        {(void **)&se.avcodec_receive_frame, "avcodec_receive_frame"},
        {(void **)&se.av_packet_alloc, "av_packet_alloc"}, {(void **)&se.av_packet_free, "av_packet_free"},
        {(void **)&se.av_packet_unref, "av_packet_unref"}, {(void **)&se.av_packet_move_ref, "av_packet_move_ref"},
        {(void **)&se.av_new_packet, "av_new_packet"}, {(void **)&se.av_frame_alloc, "av_frame_alloc"},
        {(void **)&se.av_frame_free, "av_frame_free"}, {(void **)&se.av_frame_ref, "av_frame_ref"},
        {(void **)&se.av_frame_make_writable, "av_frame_make_writable"},
        {(void **)&se.av_opt_get_int, "av_opt_get_int"},
    };
    for (size_t i = 0; i < sizeof names / sizeof *names; i++)
        if (!(*names[i].slot = dlsym(RTLD_DEFAULT, names[i].name))) return 0;
    se.open2 = (int (*)(void *, const void *, void **))real_open2;
    se.send_frame = (int (*)(void *, const void *))real_send;
    se.receive_packet = (int (*)(void *, void *))real_recv;
    se.free_context = (void (*)(void **))real_free;
    if (!se.open2 || !se.send_frame || !se.receive_packet || !se.free_context) return 0;
    if (se.avcodec_version() != SE_LAVC || se.avutil_version() != SE_LAVU) return 0;
    se.aac_encoder = se.avcodec_find_encoder(SE_ID_AAC);
    se.aac_decoder = se.avcodec_find_decoder(SE_ID_AAC);
    if (!se.aac_encoder || !se.aac_decoder) return 0;
    se_api_state = 1;
    return 1;
}

/* ---- Engine's extradata: AAC-LC, channel configuration 0, and FFmpeg 4.4's octagonal PCE ---- */
struct se_bits { const uint8_t *p; int n, at; };
static int se_get(struct se_bits *b, int count) {
    int v = 0;
    while (count--) {
        if (b->at >= b->n * 8) return -1;
        v = v << 1 | (b->p[b->at >> 3] >> (7 - (b->at & 7)) & 1);
        b->at++;
    }
    return v;
}
static int se_rate_index(int rate) {
    static const int rates[] = {96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350};
    for (int i = 0; i < 13; i++)
        if (rates[i] == rate) return i;
    return -1;
}
static int se_engine_extradata(const uint8_t *e, int n, int rate) {
    struct se_bits b = {e, n, 0};
    int sfi = se_rate_index(rate);
    if (sfi < 0 || se_get(&b, 5) != 2 || se_get(&b, 4) != sfi || se_get(&b, 4) != 0 || se_get(&b, 3) != 0) return 0;
    /* program_config_element: tag, object type, rate, counts, mixdowns, then each element */
    if (se_get(&b, 4) < 0 || se_get(&b, 2) != 1 || se_get(&b, 4) != sfi) return 0;
    if (se_get(&b, 4) != 2 || se_get(&b, 4) != 1 || se_get(&b, 4) != 2 || se_get(&b, 2) != 0 ||
        se_get(&b, 3) != 0 || se_get(&b, 4) != 0 || se_get(&b, 1) != 0 || se_get(&b, 1) != 0 || se_get(&b, 1) != 0)
        return 0;
    static const int want[5][2] = {{1, 0}, {0, 0}, {1, 1}, {1, 2}, {0, 1}}; /* front CPE0 SCE0, side CPE1, back CPE2 SCE1 */
    for (int i = 0; i < 5; i++)
        if (se_get(&b, 1) != want[i][0] || se_get(&b, 4) != want[i][1]) return 0;
    return 1;
}


/* ---- state (one render at a time: Engine's stems queue renders tracks one after another) ---- */
enum { SE_WAIT = 1, SE_SUB, SE_PASS };
struct se_pkt { int64_t pts, dur; int size; uint8_t *data; };
struct se_frame { int64_t start; int n; void *f; };
static struct se_state {
    void *ctx;                    /* the stems writer's encoder, or NULL */
    int mode, rate, conn_fd, session, ended, end_ok, sent_null, replied;
    uint64_t end_frames;
    int64_t base, sent, sends;    /* Engine's first frame pts, samples and frames it sent */
    int64_t next;                 /* relative pts of the packet Engine gets next (-1024 first) */
    int64_t last_end, handed;     /* end of the last renderer packet received; renderer packets handed */
    int last_short;
    struct se_frame *fr; int nfr, capfr; size_t fr_bytes;
    struct se_pkt *pk; int npk, cappk, headpk; size_t pk_bytes;
    float *win; int64_t win_first, win_frames, win_cap; int win_done;
    void *out[8]; int nout;       /* real-encoder packets due to Engine after a take-over */
    char why[96];
} st = {.conn_fd = -1};
static int se_listen_fd = -1;
static pthread_mutex_t se_mu = PTHREAD_MUTEX_INITIALIZER;

static void se_reply(const char *msg) {
    if (st.conn_fd >= 0 && !st.replied) (void)send(st.conn_fd, msg, strlen(msg), MSG_NOSIGNAL | MSG_DONTWAIT);
    st.replied = 1;
}

static void se_drop_state(void) {
    for (int i = 0; i < st.nfr; i++) se.av_frame_free(&st.fr[i].f);
    for (int i = st.headpk; i < st.npk; i++) free(st.pk[i].data);
    for (int i = 0; i < st.nout; i++) se.av_packet_free(&st.out[i]);
    free(st.fr);
    free(st.pk);
    free(st.win);
    if (st.conn_fd >= 0) close(st.conn_fd);
    memset(&st, 0, sizeof st);
    st.conn_fd = -1;
}

static int se_listen(void) {
    if (se_listen_fd >= 0) return 0;
    int fd = socket(AF_UNIX, SOCK_SEQPACKET | SOCK_NONBLOCK | SOCK_CLOEXEC, 0);
    if (fd < 0) return -1;
    struct sockaddr_un a = {.sun_family = AF_UNIX};
    int len = snprintf(a.sun_path + 1, sizeof a.sun_path - 1, "enginex-stems-aac.%d", (int)getpid());
    if (bind(fd, (struct sockaddr *)&a, (socklen_t)(offsetof(struct sockaddr_un, sun_path) + 1 + len)) || listen(fd, 4)) {
        close(fd);
        return -1;
    }
    se_listen_fd = fd;
    return 0;
}

/* Only a child of this Engine (the stems-processor it started) may feed packets. */
static int se_peer_ok(int fd) {
    struct ucred cr;
    socklen_t l = sizeof cr;
    if (getsockopt(fd, SOL_SOCKET, SO_PEERCRED, &cr, &l) || cr.pid <= 0) return 0;
    char path[48], buf[256];
    snprintf(path, sizeof path, "/proc/%d/stat", (int)cr.pid);
    int sfd = (int)syscall(SYS_openat, AT_FDCWD, path, O_RDONLY | O_CLOEXEC);
    if (sfd < 0) return 0;
    ssize_t n = read(sfd, buf, sizeof buf - 1);
    close(sfd);
    if (n <= 0) return 0;
    buf[n] = 0;
    char *rp = strrchr(buf, ')'), state;
    int ppid = 0;
    return rp && sscanf(rp + 1, " %c %d", &state, &ppid) == 2 && ppid == (int)getpid();
}

static void se_accept(void) {
    for (;;) {
        int fd = se_listen_fd >= 0 ? accept4(se_listen_fd, NULL, NULL, SOCK_NONBLOCK | SOCK_CLOEXEC) : -1;
        if (fd < 0) return;
        if (st.conn_fd != -1 || !st.ctx || !se_peer_ok(fd)) { /* one session per render; strangers refused */
            close(fd);
            continue;
        }
        st.conn_fd = fd;
    }
}

static void se_refuse_pending(void) {
    for (int fd; se_listen_fd >= 0 && (fd = accept4(se_listen_fd, NULL, NULL, SOCK_NONBLOCK | SOCK_CLOEXEC)) >= 0;) {
        (void)send(fd, "F", 1, MSG_NOSIGNAL | MSG_DONTWAIT);
        close(fd);
    }
}

/* One message from the child; -1 means "do not trust this session". */
static int se_message(const uint8_t *m, ssize_t n) {
    uint32_t u32, v[6];
    int64_t i64;
    uint64_t u64;
    switch (n > 0 ? m[0] : 0) {
    case 'S':
        if (n < 40 || st.session) return -1;
        memcpy(v, m + 4, sizeof v);
        if (m[1] != 1 || (int)v[0] != st.rate || v[1] != 8 || v[2] != SE_LAYOUT || v[3] != 640000 ||
            v[4] != SE_FRAME || v[5] != SE_PADDING || memcmp(m + 28, "ff44-oct8", 9))
            return -1;
        st.session = 1;
        st.last_end = -SE_PADDING;
        return 0;
    case 'P': {
        if (n < 24 || !st.session || st.ended) return -1;
        memcpy(&u32, m + 4, 4);
        if (u32 == 0 || u32 > 8192 || (size_t)n != 24 + (size_t)u32) return -1;
        struct se_pkt p = {.size = (int)u32};
        memcpy(&i64, m + 8, 8);
        p.pts = i64;
        memcpy(&i64, m + 16, 8);
        p.dur = i64;
        /* contiguous from -1024, 1..1024 frames each, only the last one short */
        if (p.pts != st.last_end || p.dur < 1 || p.dur > SE_FRAME || st.last_short) return -1;
        if (st.pk_bytes + u32 > se_max_queued || !(p.data = malloc(u32))) return -1;
        memcpy(p.data, m + 24, u32);
        if (st.npk == st.cappk) {
            int cap = st.cappk ? 2 * st.cappk : 256;
            struct se_pkt *g = realloc(st.pk, (size_t)cap * sizeof *g);
            if (!g) { free(p.data); return -1; }
            st.pk = g, st.cappk = cap;
        }
        st.pk[st.npk++] = p;
        st.pk_bytes += u32;
        st.last_end = p.pts + p.dur;
        st.last_short = p.dur != SE_FRAME;
        return 0;
    }
    case 'E':
        if (n < 16 || !st.session || st.ended) return -1;
        memcpy(&u64, m + 8, 8);
        st.ended = 1, st.end_ok = m[1] == 1, st.end_frames = u64;
        return 0;
    case 'W':
        if (n < 16 || st.win_done) return -1;
        memcpy(&u32, m + 4, 4);
        memcpy(&u64, m + 8, 8);
        if ((size_t)n != 16 + (size_t)u32 * 32) return -1;
        if (!st.win) {
            st.win_cap = 6 * 48000; /* the child sends 2 s; up to 6 s at 48 kHz is accepted */
            if (!(st.win = malloc((size_t)st.win_cap * 32))) return -1;
            st.win_first = (int64_t)u64;
        }
        if ((int64_t)u64 != st.win_first + st.win_frames || st.win_frames + u32 > st.win_cap) return -1;
        memcpy(st.win + st.win_frames * 8, m + 16, (size_t)u32 * 32);
        st.win_frames += u32;
        st.win_done = m[1] != 0;
        return 0;
    }
    return -1;
}

/* Reads what the child has sent; with wait_ms > 0 keeps reading until cond() holds, the child is gone,
 * a message was refused, or the time is up. */
static void se_pump(int wait_ms, int (*cond)(void)) {
    static uint8_t buf[16 + 2048 * 32];
    struct timespec t0, t;
    clock_gettime(CLOCK_MONOTONIC, &t0);
    for (;;) {
        if (st.conn_fd == -1) se_accept();
        while (st.conn_fd >= 0) {
            ssize_t n = recv(st.conn_fd, buf, sizeof buf, MSG_DONTWAIT | MSG_TRUNC);
            if (n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR)) break;
            if (n > 0 && n <= (ssize_t)sizeof buf && !se_message(buf, n)) continue;
            if (n != 0 && !st.why[0]) snprintf(st.why, sizeof st.why, "malformed or out-of-order message");
            close(st.conn_fd); /* closed by the child (n == 0) or refused */
            st.conn_fd = -2;
        }
        if (wait_ms <= 0 || !cond || cond() || st.conn_fd == -2 || st.why[0] || st.ended) return; /* ended: no more */
        clock_gettime(CLOCK_MONOTONIC, &t);
        long el = (t.tv_sec - t0.tv_sec) * 1000 + (t.tv_nsec - t0.tv_nsec) / 1000000;
        if (el >= wait_ms) return;
        struct pollfd pf = {st.conn_fd >= 0 ? st.conn_fd : se_listen_fd, POLLIN, 0};
        (void)poll(&pf, 1, wait_ms - el < 50 ? (int)(wait_ms - el) : 50);
    }
}

/* ---- frames Engine sent ---- */
static int se_keep(const void *frame, int64_t start, int n) {
    if (st.fr_bytes + (size_t)n * 32 > se_max_retained) return -1;
    void *c = se.av_frame_alloc();
    if (!c || se.av_frame_ref(c, frame) < 0 || se.av_frame_make_writable(c) < 0) { /* a private copy */
        if (c) se.av_frame_free(&c);
        return -1;
    }
    if (st.nfr == st.capfr) {
        int cap = st.capfr ? 2 * st.capfr : 16;
        struct se_frame *g = realloc(st.fr, (size_t)cap * sizeof *g);
        if (!g) { se.av_frame_free(&c); return -1; }
        st.fr = g, st.capfr = cap;
    }
    st.fr[st.nfr++] = (struct se_frame){start, n, c};
    st.fr_bytes += (size_t)n * 32;
    return 0;
}

static void se_trim_frames(int64_t from) { /* frees kept frames that end before `from` */
    int k = 0;
    while (k < st.nfr && st.fr[k].start + st.fr[k].n <= from) {
        st.fr_bytes -= (size_t)st.fr[k].n * 32;
        se.av_frame_free(&st.fr[k].f);
        k++;
    }
    memmove(st.fr, st.fr + k, (size_t)(st.nfr - k) * sizeof *st.fr);
    st.nfr -= k;
}

static int se_frame_in_window(const void *frame, int64_t start, int n) { /* 1 if equal to the child's window */
    float **pl = SE_AT(frame, SE_F_EXT, float **);
    for (int j = 0; j < n; j++) {
        int64_t t = start + j - st.win_first;
        if (t < 0 || t >= st.win_frames) continue;
        for (int c = 0; c < 8; c++)
            if (memcmp(&pl[c][j], &st.win[t * 8 + c], sizeof(float))) return 0;
    }
    return 1;
}

/* Engine's own decoder must turn the renderer's packets back into the child's window: every active plane at
 * least 6 dB above its error after an 8-tap low-pass (noise substitution does not count), silent planes silent,
 * and a stereo stem with real width keeps its side signal the right way round. */
static int se_check(char *why, size_t whylen) {
    int64_t s0 = st.win_first, s1 = st.win_first + st.win_frames, len = s1 - s0 - 3 * SE_FRAME;
    void *dec = se.avcodec_alloc_context3(se.aac_decoder), *par = se.avcodec_parameters_alloc();
    void *pkt = se.av_packet_alloc(), *fr = se.av_frame_alloc();
    float *got = calloc((size_t)(s1 - s0) * 8, sizeof(float));
    int ok = 0;
    int64_t at = -SE_PADDING;
    if (len < st.rate) { snprintf(why, whylen, "check window too short"); goto out; }
    if (!dec || !par || !pkt || !fr || !got) { snprintf(why, whylen, "no memory for the check"); goto out; }
    if (se.avcodec_parameters_from_context(par, st.ctx) < 0 || se.avcodec_parameters_to_context(dec, par) < 0 ||
        se.open2(dec, se.aac_decoder, NULL) < 0) {
        snprintf(why, whylen, "Engine's decoder did not open");
        goto out;
    }
    for (int i = st.headpk; i < st.npk && at < s0 + len; i++) {
        const struct se_pkt *p = &st.pk[i];
        if (se.av_new_packet(pkt, p->size) < 0) { snprintf(why, whylen, "no memory for the check"); goto out; }
        memcpy(SE_AT(pkt, SE_P_DATA, uint8_t *), p->data, (size_t)p->size);
        SE_AT(pkt, SE_P_PTS, int64_t) = SE_AT(pkt, SE_P_DTS, int64_t) = p->pts;
        SE_AT(pkt, SE_P_DUR, int64_t) = p->dur;
        int r = se.avcodec_send_packet(dec, pkt);
        se.av_packet_unref(pkt);
        if (r < 0) { snprintf(why, whylen, "Engine's decoder refused a packet"); goto out; }
        while (se.avcodec_receive_frame(dec, fr) == 0) {
            int n = SE_AT(fr, SE_F_NB, int);
            float **pl = SE_AT(fr, SE_F_EXT, float **);
            for (int j = 0; j < n; j++, at++)
                if (at >= s0 && at < s1)
                    for (int c = 0; c < 8; c++) got[(at - s0) * 8 + c] = pl[c][j];
        }
    }
    if (at < s0 + len) { snprintf(why, whylen, "packets do not cover the window"); goto out; }
    double pin[8] = {0}, perr[8] = {0}, sp[4] = {0}, mp[4] = {0}, se2[4] = {0};
    double a[8] = {0}, b[8] = {0}; /* running 8-tap sums */
    for (int64_t t = 0; t < len; t++) {
        for (int c = 0; c < 8; c++) {
            a[c] += st.win[t * 8 + c] - (t >= 8 ? st.win[(t - 8) * 8 + c] : 0.0f);
            b[c] += got[t * 8 + c] - (t >= 8 ? got[(t - 8) * 8 + c] : 0.0f);
        }
        if (t < 8) continue;
        for (int c = 0; c < 8; c++) pin[c] += a[c] * a[c] / 64, perr[c] += (a[c] - b[c]) * (a[c] - b[c]) / 64;
        for (int s = 0; s < 4; s++) {
            double sa = a[2 * s] - a[2 * s + 1], sb = b[2 * s] - b[2 * s + 1], ma = a[2 * s] + a[2 * s + 1];
            sp[s] += sa * sa / 64, mp[s] += ma * ma / 64, se2[s] += (sa - sb) * (sa - sb) / 64;
        }
    }
    double fl = 1e-5 * (double)(len - 8); /* -50 dBFS mean power */
    int active = 0;
    for (int c = 0; c < 8; c++) {
        if (pin[c] > fl) {
            active++;
            if (pin[c] < 3.981 * perr[c]) { snprintf(why, whylen, "plane %d differs", c); goto out; } /* < 6 dB */
        } else if (perr[c] > 10 * fl) { snprintf(why, whylen, "plane %d not silent", c); goto out; }
    }
    for (int s = 0; s < 4; s++)
        if (sp[s] > fl && sp[s] > 0.01 * mp[s] && sp[s] < 0.501 * se2[s]) { /* side SNR < -3 dB */
            snprintf(why, whylen, "stem %d left and right swapped", s);
            goto out;
        }
    if (active < 2) { snprintf(why, whylen, "check window too quiet"); goto out; }
    ok = 1;
out:
    free(got);
    if (fr) se.av_frame_free(&fr);
    if (pkt) se.av_packet_free(&pkt);
    if (par) se.avcodec_parameters_free(&par);
    if (dec) se.free_context(&dec);
    return ok;
}

/* Engine's real encoder takes over. It sees SE_WARM kept frames before `from` and every kept frame after it;
 * its packets before `from` are dropped. With from == -1024 and nothing kept it simply encodes everything,
 * exactly as stock. With flush it is also drained (Engine already sent NULL). */
static void se_take_over(int64_t from, const char *why, int flush) {
    if (!st.why[0]) snprintf(st.why, sizeof st.why, "%s", why);
    st.mode = SE_PASS;
    char msg[100];
    snprintf(msg, sizeof msg, "F%s", st.why);
    se_reply(msg);
    if (st.conn_fd >= 0) close(st.conn_fd); /* the child stops sending; late connections are refused below */
    st.conn_fd = -2;
    void *pkt = se.av_packet_alloc();
    for (int i = 0; pkt && i <= st.nfr; i++) {
        if (i < st.nfr && st.fr[i].start + st.fr[i].n <= from - SE_WARM * SE_FRAME) continue;
        if (i == st.nfr && !flush) break;
        if (se.send_frame(st.ctx, i < st.nfr ? st.fr[i].f : NULL) < 0) break;
        while (se.receive_packet(st.ctx, pkt) == 0) {
            void *q = NULL;
            if (SE_AT(pkt, SE_P_PTS, int64_t) - st.base >= from && st.nout < 8 && (q = se.av_packet_alloc())) {
                se.av_packet_move_ref(q, pkt);
                st.out[st.nout++] = q;
            } else {
                se.av_packet_unref(pkt);
            }
        }
    }
    if (pkt) se.av_packet_free(&pkt);
    se_trim_frames(INT64_MAX);
    free(st.win);
    st.win = NULL;
    se_log("Engine encodes from frame %lld on (%s); %lld renderer packets used", (long long)(from < 0 ? 0 : from),
           st.why, (long long)st.handed);
}

static int se_pop_out(void *dst) {
    if (!st.nout) return 0;
    se.av_packet_move_ref(dst, st.out[0]);
    se.av_packet_free(&st.out[0]);
    memmove(st.out, st.out + 1, (size_t)(st.nout - 1) * sizeof *st.out);
    st.nout--;
    return 1;
}

static int se_have_next(void) { return st.headpk < st.npk; }
/* Engine's writer encodes whole frames only (sandbox, 2026-11-30: 3307500 frames returned, 3229 x 1024 encoded): a
 * last part shorter than a frame never reaches its encoder, while the renderer encoded it. The packets Engine takes
 * stop before that part either way. */
static int se_end_matches(void) {
    int64_t e = (int64_t)st.end_frames;
    return e == st.sent || (st.sent % SE_FRAME == 0 && e > st.sent && e - st.sent < SE_FRAME);
}
static int se_have_window(void) { return st.win_done && st.last_end >= st.win_first + st.win_frames - 3 * SE_FRAME; }
static int se_have_end(void) { return st.ended && st.headpk < st.npk; }

/* ---- entry points: the hook's exported avcodec_* call these with the real functions ---- */
static int se_open2(void *ctx, const void *codec, void **opts, void *ro, void *rs, void *rr, void *rf) {
    int rc = ((int (*)(void *, const void *, void **))ro)(ctx, codec, opts);
    if (rc < 0 || !ctx || !codec || !se_allowed()) return rc;
    char name[17] = "";
    if (pthread_getname_np(pthread_self(), name, sizeof name) || strcmp(name, "StemRender")) return rc;
    pthread_mutex_lock(&se_mu);
    int64_t ac = 0, lay = 0, b = 0, ar = 0, fs = 0;
    void *par = NULL;
    if (!se_api_init(ro, rs, rr, rf) || codec != se.aac_encoder || se.av_opt_get_int(ctx, "ac", 0, &ac) < 0 ||
        se.av_opt_get_int(ctx, "channel_layout", 0, &lay) < 0 || se.av_opt_get_int(ctx, "b", 0, &b) < 0 ||
        se.av_opt_get_int(ctx, "ar", 0, &ar) < 0 || se.av_opt_get_int(ctx, "frame_size", 0, &fs) < 0 ||
        ac != 8 || lay != SE_LAYOUT || b != 640000 || fs != SE_FRAME || !(par = se.avcodec_parameters_alloc()))
        goto done;
    int ok = se.avcodec_parameters_from_context(par, ctx) >= 0 &&
             se_engine_extradata(SE_AT(par, SE_PAR_EXTRA, uint8_t *), SE_AT(par, SE_PAR_EXTRA_SIZE, int), (int)ar);
    se.avcodec_parameters_free(&par);
    if (!ok || se_listen()) goto done;
    if (st.ctx) se_drop_state(); /* a render that never freed its encoder */
    se_refuse_pending();         /* children of earlier renders: this render's child starts after this */
    st.mode = SE_WAIT;
    st.rate = (int)ar;
    st.next = -SE_PADDING;
    __atomic_store_n(&st.ctx, ctx, __ATOMIC_RELEASE);
done:
    pthread_mutex_unlock(&se_mu);
    return rc;
}

static int se_send_frame(void *ctx, const void *frame, void *rs) {
    int (*real)(void *, const void *) = (int (*)(void *, const void *))rs;
    if (!ctx || ctx != __atomic_load_n(&st.ctx, __ATOMIC_ACQUIRE)) return real(ctx, frame);
    pthread_mutex_lock(&se_mu);
    int rc = 0;
    if (st.mode == SE_PASS) {
        se_refuse_pending();
        rc = real(ctx, frame);
        goto done;
    }
    se_pump(0, NULL);
    if (!frame && st.mode == SE_WAIT) { /* no frame at all: nothing to substitute */
        se_take_over(-SE_PADDING, "no frames", 0);
        rc = real(ctx, frame);
        goto done;
    }
    if (!frame) { /* Engine's flush: the next receive gets its last packet */
        rc = st.sent_null ? SE_EOF : 0;
        st.sent_null = 1;
        goto done;
    }
    int n = SE_AT(frame, SE_F_NB, int);
    int64_t pts = SE_AT(frame, SE_F_PTS, int64_t), start = st.sent;
    if (!st.sends) st.base = pts;
    if (st.mode == SE_WAIT) {
        /* Decided on Engine's first frame. A child that renders this way connects before it releases any stems
         * and has its session and window queued by then; one that does not, never connects (or closes). */
        char why[96] = "";
        if (st.conn_fd == -1) snprintf(why, sizeof why, "no renderer packets");
        else {
            se_pump(se_wait_window_ms, se_have_window);
            if (!st.session) snprintf(why, sizeof why, "%s", st.why[0] ? st.why : "no session from the renderer");
            else if (!st.win_done) snprintf(why, sizeof why, "no check window");
            else if (!se_have_window()) snprintf(why, sizeof why, "packets do not cover the check window");
            else if (st.why[0]) snprintf(why, sizeof why, "%s", st.why);
            else if (!se_check(why, sizeof why) && !why[0]) snprintf(why, sizeof why, "check failed");
        }
        if (why[0]) {
            se_take_over(-SE_PADDING, why, 0);
            rc = real(ctx, frame);
            goto done;
        }
        st.mode = SE_SUB;
        se_reply("V");
        se_log("renderer packets match Engine's decoder over frames %lld..%lld", (long long)st.win_first,
               (long long)(st.win_first + st.win_frames));
    }
    st.sends++;
    st.sent += n;
    if (n <= 0 || n > SE_FRAME || pts != st.base + start || !se_frame_in_window(frame, start, n) || se_keep(frame, start, n)) {
        se_take_over(st.next, n <= 0 || n > SE_FRAME || pts != st.base + start ? "unexpected frame" :
                     se_frame_in_window(frame, start, n) ? "no memory for kept frames" : "Engine's frame differs from the window", 0);
        rc = real(ctx, frame); /* the frame that was not kept goes to the real encoder now */
        goto done;
    }
    if (st.win && start >= st.win_first + st.win_frames) { /* past the window: free it */
        free(st.win);
        st.win = NULL;
    }
done:
    pthread_mutex_unlock(&se_mu);
    return rc;
}

static int se_receive_packet(void *ctx, void *pkt, void *rr) {
    int (*real)(void *, void *) = (int (*)(void *, void *))rr;
    if (!ctx || ctx != __atomic_load_n(&st.ctx, __ATOMIC_ACQUIRE)) return real(ctx, pkt);
    pthread_mutex_lock(&se_mu);
    int rc = 0;
    if (se_pop_out(pkt)) goto done;
    if (st.mode != SE_SUB) {
        rc = st.mode == SE_PASS ? real(ctx, pkt) : SE_EAGAIN;
        goto done;
    }
    /* the real encoder: EAGAIN after the first frame, then one packet per frame (packet k after frame k + 1) */
    if (!st.sent_null && st.sends < st.handed + 2) {
        rc = SE_EAGAIN;
        goto done;
    }
    se_pump(st.sent_null ? se_wait_end_ms : se_wait_packet_ms, st.sent_null ? se_have_end : se_have_next);
    const char *why = NULL;
    if (!se_have_next()) why = st.why[0] ? st.why : "renderer packet late or missing";
    else if (st.sent_null && !st.ended) why = "no end from the renderer";
    else if (st.sent_null && (!st.end_ok || !se_end_matches())) why = "renderer frame count differs";
    else if (st.pk[st.headpk].pts != st.next) why = "renderer packet out of order";
    if (why) {
        se_take_over(st.next, why, st.sent_null);
        rc = se_pop_out(pkt) ? 0 : st.sent_null ? SE_EOF : real(ctx, pkt);
        goto done;
    }
    struct se_pkt *p = &st.pk[st.headpk];
    if (se.av_new_packet(pkt, p->size) < 0) {
        rc = -ENOMEM;
        goto done;
    }
    memcpy(SE_AT(pkt, SE_P_DATA, uint8_t *), p->data, (size_t)p->size);
    SE_AT(pkt, SE_P_PTS, int64_t) = SE_AT(pkt, SE_P_DTS, int64_t) = st.base + p->pts;
    SE_AT(pkt, SE_P_DUR, int64_t) = p->dur;
    SE_AT(pkt, SE_P_FLAGS, int) |= 1; /* AV_PKT_FLAG_KEY: the encoder marks every AAC packet */
    st.next = p->pts + p->dur;
    st.pk_bytes -= (size_t)p->size;
    free(p->data);
    if (++st.headpk > 512 && st.headpk * 2 > st.npk) {
        memmove(st.pk, st.pk + st.headpk, (size_t)(st.npk - st.headpk) * sizeof *st.pk);
        st.npk -= st.headpk;
        st.headpk = 0;
    }
    st.handed++;
    se_trim_frames(st.next - (SE_WARM + 1) * SE_FRAME);
done:
    pthread_mutex_unlock(&se_mu);
    return rc;
}

static void se_free_context(void **pctx, void *rf) {
    if (pctx && *pctx && *pctx == __atomic_load_n(&st.ctx, __ATOMIC_ACQUIRE)) {
        pthread_mutex_lock(&se_mu);
        if (st.mode == SE_SUB)
            se_log("Engine wrote %lld renderer packets for %lld frames", (long long)st.handed, (long long)st.sent);
        se_drop_state();
        __atomic_store_n(&st.ctx, NULL, __ATOMIC_RELEASE);
        pthread_mutex_unlock(&se_mu);
    }
    ((void (*)(void **))rf)(pctx);
}
#endif
