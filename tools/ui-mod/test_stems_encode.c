/* test_stems_encode.c: stems_encode.h against Engine's own FFmpeg 4.4 (#197). Run by test_stems_encode.sh on an ARM
 * build host, once as armhf (SC5000 / SC LIVE 4 libraries) and once as aarch64 (PRIME 4 G2 / SYSTEM ONE libraries).
 * The writer below drives the encoder the way Engine's ffmpegFileWriter does (traced in a sandbox, 2026-11-30):
 * one send_frame then one receive_packet per 1024-frame frame, then send_frame(NULL), one receive, free.
 * A forked child plays the stems-processor and feeds the renderer side of the protocol. */
#define _GNU_SOURCE
#include <assert.h>
#include <stddef.h>
#include <sys/prctl.h>
#include <sys/wait.h>
#include <libavcodec/avcodec.h>
#include <libavutil/channel_layout.h>
#include <libavutil/frame.h>
#include <libavutil/opt.h>

static int se_allowed(void) { return 1; }
#include "stems_encode.h"

_Static_assert(offsetof(AVFrame, extended_data) == SE_F_EXT, "AVFrame.extended_data");
_Static_assert(offsetof(AVFrame, nb_samples) == SE_F_NB, "AVFrame.nb_samples");
_Static_assert(offsetof(AVFrame, pts) == SE_F_PTS, "AVFrame.pts");
_Static_assert(offsetof(AVPacket, pts) == SE_P_PTS && offsetof(AVPacket, dts) == SE_P_DTS, "AVPacket.pts/dts");
_Static_assert(offsetof(AVPacket, data) == SE_P_DATA && offsetof(AVPacket, size) == SE_P_SIZE, "AVPacket.data/size");
_Static_assert(offsetof(AVPacket, flags) == SE_P_FLAGS && offsetof(AVPacket, duration) == SE_P_DUR, "AVPacket.flags/duration");
_Static_assert(offsetof(AVCodecParameters, extradata) == SE_PAR_EXTRA, "AVCodecParameters.extradata");
_Static_assert(offsetof(AVCodecParameters, extradata_size) == SE_PAR_EXTRA_SIZE, "AVCodecParameters.extradata_size");
_Static_assert(LIBAVCODEC_VERSION_INT == SE_LAVC && LIBAVUTIL_VERSION_INT == SE_LAVU, "FFmpeg 4.4 headers");

enum { RATE = 44100, SECONDS = 9, N = RATE * SECONDS + 517 }; /* ends on a short frame, as most tracks do */
static float *planes;                                          /* N x 8, frame-major (what the child returns) */

struct pk { int64_t pts, dur; int size; uint8_t data[8192]; };
struct stream { struct pk *p; int n; };

static int failures;
#define CHECK(c, ...) do { if (!(c)) { failures++; printf("FAIL %s:%d: ", __FILE__, __LINE__); printf(__VA_ARGS__); printf("\n"); } } while (0)

/* Deterministic content: every plane active; stem 0 (planes 0/1) is wide stereo. */
static void make_planes(void) {
    planes = malloc(sizeof(float) * N * 8);
    uint32_t r = 12345;
    double y = 0;
    for (int t = 0; t < N; t++) {
        double s = (double)t / RATE;
        r = r * 1664525u + 1013904223u;
        double noise = ((r >> 8) / 16777216.0 - 0.5);
        y = 0.97 * y + 0.03 * noise;
        float *f = planes + (size_t)t * 8;
        f[0] = (float)(0.20 * sin(2 * M_PI * 440 * s) + 0.10 * sin(2 * M_PI * 660 * s));
        f[1] = (float)(0.20 * sin(2 * M_PI * 554 * s + 1.0) - 0.08 * sin(2 * M_PI * 330 * s));
        f[2] = f[3] = (float)(0.30 * sin(2 * M_PI * 55 * s) * (0.6 + 0.4 * sin(2 * M_PI * 0.5 * s)));
        double pulse = fmod(s, 0.5) < 0.03 ? sin(2 * M_PI * 120 * s) : 0;
        f[4] = (float)(0.4 * pulse + 0.5 * y);
        f[5] = (float)(0.4 * pulse - 0.5 * y);
        f[6] = (float)(0.15 * sin(2 * M_PI * 880 * s) * sin(2 * M_PI * 0.25 * s));
        f[7] = (float)(0.15 * sin(2 * M_PI * 1100 * s) * cos(2 * M_PI * 0.25 * s));
    }
}

static AVFrame *frame_at(int64_t start, int n, const int *perm) {
    AVFrame *f = av_frame_alloc();
    f->nb_samples = n;
    f->format = AV_SAMPLE_FMT_FLTP;
    f->channel_layout = SE_LAYOUT;
    f->channels = 8;
    f->sample_rate = RATE;
    assert(av_frame_get_buffer(f, 0) == 0);
    for (int c = 0; c < 8; c++)
        for (int j = 0; j < n; j++) ((float *)f->extended_data[c])[j] = planes[(size_t)(start + j) * 8 + (perm ? perm[c] : c)];
    f->pts = start;
    return f;
}

static AVCodecContext *engine_encoder(void) {
    AVCodec *c = avcodec_find_encoder(AV_CODEC_ID_AAC);
    AVCodecContext *e = avcodec_alloc_context3(c);
    e->channels = 8;
    e->channel_layout = SE_LAYOUT;
    e->sample_rate = RATE;
    e->sample_fmt = AV_SAMPLE_FMT_FLTP;
    e->bit_rate = 640000;
    e->time_base = (AVRational){1, RATE};
    e->flags |= AV_CODEC_FLAG_GLOBAL_HEADER;
    return e;
}

static void add(struct stream *s, const AVPacket *p) {
    s->p = realloc(s->p, sizeof *s->p * (size_t)(s->n + 1));
    struct pk *k = &s->p[s->n++];
    k->pts = p->pts, k->dur = p->duration, k->size = p->size;
    assert(p->size <= (int)sizeof k->data);
    memcpy(k->data, p->data, (size_t)p->size);
}

/* A plain encode of every frame. The renderer's streams use the twoloop coder: same packet layout as Engine's,
 * different bytes, so a substituted stream can be told from Engine's own. perm swaps planes for the negative cases. */
static struct stream computer_n(const int *perm, const char *coder, int64_t frames);
static struct stream computer(const int *perm, const char *coder) { return computer_n(perm, coder, N); }
static struct stream computer_n(const int *perm, const char *coder, int64_t frames) {
    struct stream s = {0};
    AVCodecContext *e = engine_encoder();
    if (coder) assert(av_opt_set(e->priv_data, "aac_coder", coder, 0) == 0);
    assert(avcodec_open2(e, e->codec, NULL) == 0);
    AVPacket *p = av_packet_alloc();
    for (int64_t t = 0;; t += 1024) {
        AVFrame *f = t < frames ? frame_at(t, (int)(frames - t < 1024 ? frames - t : 1024), perm) : NULL;
        assert(avcodec_send_frame(e, f) == 0);
        av_frame_free(&f);
        while (avcodec_receive_packet(e, p) == 0) { add(&s, p); av_packet_unref(p); }
        if (t >= frames) break;
    }
    av_packet_free(&p);
    avcodec_free_context(&e);
    return s;
}

/* Engine's writer: what it hands to av_write_frame. Runs on a thread named StemRender. Engine opens the writer in
 * initialize() and starts the stems-processor child on the first block afterwards: start_child() runs there. */
static pid_t child_pid;
static pid_t (*start_child)(void);
static int64_t writer_zero_from = -1;
static struct stream engine_writer(int set_name) {
    if (set_name) prctl(PR_SET_NAME, "StemRender", 0, 0, 0);
    struct stream s = {0};
    AVCodecContext *e = engine_encoder();
    assert(se_open2(e, e->codec, NULL, (void *)avcodec_open2, (void *)avcodec_send_frame,
                    (void *)avcodec_receive_packet, (void *)avcodec_free_context) == 0);
    child_pid = start_child ? start_child() : 0;
    AVPacket *p = av_packet_alloc();
    for (int64_t t = 0; t + 1024 <= N; t += 1024) { /* whole frames only: Engine never encodes the short tail */
        AVFrame *f = frame_at(t, 1024, NULL);
        if (writer_zero_from >= 0 && t >= writer_zero_from)
            for (int c = 0; c < 8; c++) memset(f->extended_data[c], 0, 1024 * sizeof(float));
        assert(se_send_frame(e, f, (void *)avcodec_send_frame) == 0);
        av_frame_free(&f);
        if (se_receive_packet(e, p, (void *)avcodec_receive_packet) == 0) { add(&s, p); av_packet_unref(p); }
    }
    assert(se_send_frame(e, NULL, (void *)avcodec_send_frame) == 0);
    if (se_receive_packet(e, p, (void *)avcodec_receive_packet) == 0) { add(&s, p); av_packet_unref(p); }
    av_packet_free(&p);
    se_free_context((void **)&e, (void *)avcodec_free_context);
    return s;
}

static int contiguous(const struct stream *a) {
    for (int i = 1; i < a->n; i++)
        if (a->p[i].pts != a->p[i - 1].pts + a->p[i - 1].dur) return 0;
    return a->n > 0 && a->p[0].pts == -1024;
}

static int same(const struct stream *a, const struct stream *b, int from, int to) {
    for (int i = from; i < to; i++)
        if (i >= a->n || i >= b->n || a->p[i].pts != b->p[i].pts || a->p[i].dur != b->p[i].dur ||
            a->p[i].size != b->p[i].size || memcmp(a->p[i].data, b->p[i].data, (size_t)a->p[i].size))
            return 0;
    return 1;
}

/* Decodes a written stream with Engine's decoder; returns the worst plane's SNR (dB) against planes over
 * [from, to) frames (to <= 0: the whole stream but its last 2048 frames). */
static double snr_range(const struct stream *s, int64_t from, int64_t to) {
    if (to <= 0) to = N - 2048;
    AVCodecContext *e = engine_encoder();
    assert(avcodec_open2(e, e->codec, NULL) == 0);
    AVCodecContext *d = avcodec_alloc_context3(avcodec_find_decoder(AV_CODEC_ID_AAC));
    AVCodecParameters *par = avcodec_parameters_alloc();
    avcodec_parameters_from_context(par, e);
    avcodec_parameters_to_context(d, par);
    assert(avcodec_open2(d, d->codec, NULL) == 0);
    AVPacket *p = av_packet_alloc();
    AVFrame *f = av_frame_alloc();
    double sig[8] = {0}, err[8] = {0};
    int64_t at = -1024;
    for (int i = 0; i < s->n; i++) {
        av_new_packet(p, s->p[i].size);
        memcpy(p->data, s->p[i].data, (size_t)s->p[i].size);
        p->pts = s->p[i].pts;
        assert(avcodec_send_packet(d, p) == 0);
        av_packet_unref(p);
        while (avcodec_receive_frame(d, f) == 0) {
            for (int j = 0; j < f->nb_samples; j++, at++)
                if (at >= from && at < to)
                    for (int c = 0; c < 8; c++) {
                        double x = planes[(size_t)at * 8 + c], y = ((float *)f->extended_data[c])[j];
                        sig[c] += x * x, err[c] += (x - y) * (x - y);
                    }
        }
    }
    double w = 1e9;
    for (int c = 0; c < 8; c++) w = fmin(w, 10 * log10(sig[c] / (err[c] + 1e-30)));
    av_frame_free(&f);
    av_packet_free(&p);
    avcodec_parameters_free(&par);
    avcodec_free_context(&d);
    avcodec_free_context(&e);
    return w;
}
static double worst_snr(const struct stream *s) { return snr_range(s, 0, 0); }

/* ---- the child (stems-processor) ---- */
enum { C_OK, C_SWAP_STEMS, C_SWAP_LR, C_NO_TAIL, C_BAD_COUNT, C_BAD_PTS, C_NONE };
static int connect_hook(pid_t engine) {
    int fd = socket(AF_UNIX, SOCK_SEQPACKET | SOCK_CLOEXEC, 0);
    struct sockaddr_un a = {.sun_family = AF_UNIX};
    int len = snprintf(a.sun_path + 1, sizeof a.sun_path - 1, "enginex-stems-aac.%d", (int)engine);
    for (int i = 0; i < 200; i++) {
        if (!connect(fd, (struct sockaddr *)&a, (socklen_t)(offsetof(struct sockaddr_un, sun_path) + 1 + len))) return fd;
        usleep(10000);
    }
    return -1;
}
static int ready_fd = -1;
static void ready(void) { /* the deck child releases stems once its window and packets are queued */
    if (ready_fd >= 0) { (void)!write(ready_fd, "r", 1); close(ready_fd); ready_fd = -1; }
}
static void sendmsg_all(int fd, const void *m, size_t n) { (void)send(fd, m, n, MSG_NOSIGNAL); }
static void child_session(int fd, int kind, const struct stream *pk) {
    uint8_t s[40] = {'S', 1};
    uint32_t v[6] = {RATE, 8, SE_LAYOUT, 640000, 1024, 1024};
    memcpy(s + 4, v, sizeof v);
    memcpy(s + 28, "ff44-oct8", 9);
    sendmsg_all(fd, s, sizeof s);
    int npk = kind == C_NO_TAIL ? pk->n / 2 : pk->n;
    for (int i = 0; i < npk; i++) {
        uint8_t m[24 + 8192];
        uint32_t size = (uint32_t)pk->p[i].size;
        int64_t pts = pk->p[i].pts + (kind == C_BAD_PTS && i == 5 ? 1024 : 0), dur = pk->p[i].dur;
        m[0] = 'P', m[1] = m[2] = m[3] = 0;
        memcpy(m + 4, &size, 4);
        memcpy(m + 8, &pts, 8);
        memcpy(m + 16, &dur, 8);
        memcpy(m + 24, pk->p[i].data, size);
        sendmsg_all(fd, m, 24 + size);
        if (i == 120) { /* the window: 2 s from frame 0, the planes Engine will get, in 2048-frame messages */
            for (int64_t t = 0; t < 2 * RATE; t += 2048) {
                uint32_t n = (uint32_t)(2 * RATE - t < 2048 ? 2 * RATE - t : 2048);
                uint8_t *w = malloc(16 + (size_t)n * 32);
                w[0] = 'W', w[1] = t + n >= 2 * RATE, w[2] = w[3] = 0;
                uint64_t first = (uint64_t)t;
                memcpy(w + 4, &n, 4);
                memcpy(w + 8, &first, 8);
                memcpy(w + 16, planes + (size_t)t * 8, (size_t)n * 32);
                sendmsg_all(fd, w, 16 + (size_t)n * 32);
                free(w);
            }
        }
    }
    if (kind != C_NO_TAIL) {
        uint8_t e[16] = {'E', 1};
        uint64_t frames = N + (kind == C_BAD_COUNT ? 1024 : 0);
        memcpy(e + 8, &frames, 8);
        sendmsg_all(fd, e, sizeof e);
    }
    char reply[100] = "";
    (void)recv(fd, reply, sizeof reply - 1, 0); /* the hook's verdict, then wait until it closes */
    char dummy;
    while (recv(fd, &dummy, 1, 0) > 0) {}
}

/* As on the deck, the child has its session and window queued before Engine gets any stems: the parent waits for
 * the child's "ready" byte before its writer starts; the hook reads the queue while it waits at the first frame. */
static int g_kind, g_stranger;
static const struct stream *g_pk;
static pid_t spawn_child(int kind, const struct stream *pk, int stranger);
static pid_t spawn_g(void) { return spawn_child(g_kind, g_pk, g_stranger); }
static struct stream run(int kind, const struct stream *pk, int stranger) { /* one render with a child */
    g_kind = kind, g_pk = pk, g_stranger = stranger, start_child = spawn_g;
    struct stream s = engine_writer(1);
    start_child = NULL;
    int st_;
    if (child_pid > 0) waitpid(child_pid, &st_, 0);
    return s;
}
static pid_t spawn_child(int kind, const struct stream *pk, int stranger) {
    pid_t engine = getpid();
    int pp[2];
    assert(pipe(pp) == 0);
    pid_t pid = fork();
    if (pid) {
        close(pp[1]);
        char b;
        (void)!read(pp[0], &b, 1);
        close(pp[0]);
        return pid;
    }
    close(pp[0]);
    ready_fd = pp[1];
    if (stranger && fork()) _exit(0); /* a grandchild: not Engine's own child */
    int fd = connect_hook(engine);
    ready();
    if (fd >= 0 && kind != C_NONE) child_session(fd, kind, pk);
    _exit(0);
}

static double now_s(void) {
    struct timespec t;
    clock_gettime(CLOCK_MONOTONIC, &t);
    return t.tv_sec + t.tv_nsec / 1e9;
}

int main(void) {
    av_log_set_level(AV_LOG_ERROR);
    const int shipped_packet_ms = se_wait_packet_ms, shipped_end_ms = se_wait_end_ms;
    se_wait_packet_ms = 400;
    se_wait_end_ms = 400;
    make_planes();
    int swap_stems[8] = {2, 3, 0, 1, 4, 5, 6, 7}, swap_lr[8] = {1, 0, 2, 3, 4, 5, 6, 7};
    /* the renderer encodes every frame (computer); Engine's own encoder sees whole frames only (plain) */
    struct stream plain = computer_n(NULL, NULL, N / 1024 * 1024), ok = computer(NULL, "twoloop");
    struct stream bad_stems = computer(swap_stems, "twoloop"), bad_lr = computer(swap_lr, "twoloop");
    CHECK(ok.n == plain.n + 1 && !same(&ok, &plain, 1, 20), "the renderer stream must differ from Engine's own");

    /* 1: stock, no child at all: exactly what the real encoder gives Engine (and Engine's one-receive flush
     *    drops the encoder's last packet, as stock does) */
    struct stream ref = engine_writer(1);
    CHECK(ref.n == plain.n - 1, "stock writer wrote %d packets for %d encoder packets", ref.n, plain.n);
    CHECK(same(&ref, &plain, 0, ref.n), "stock writer differs from a plain encode");
    printf("stock: %d packets, worst plane %.1f dB\n", ref.n, worst_snr(&ref));

    /* 2: the renderer's packets are written instead, bit for bit */
    struct stream sub = run(C_OK, &ok, 0);
    CHECK(sub.n == ref.n && same(&sub, &ok, 0, sub.n) && contiguous(&sub), "substituted stream is not the renderer's (%d packets)", sub.n);

    /* 3, 4: swapped stems or swapped left/right fail the check: stock from the start */
    struct stream s3 = run(C_SWAP_STEMS, &bad_stems, 0);
    CHECK(s3.n == ref.n && same(&s3, &ref, 0, ref.n), "swapped stems were not refused");
    struct stream s4 = run(C_SWAP_LR, &bad_lr, 0);
    CHECK(s4.n == ref.n && same(&s4, &ref, 0, ref.n), "swapped left/right was not refused");

    /* 5: the renderer stops half way: its packets, then Engine's encoder; the file has no gap */
    struct stream s5 = run(C_NO_TAIL, &ok, 0);
    /* quality: no worse than the weaker of its two sources, over the whole stream and around the take-over */
    double wr = worst_snr(&ok), ws = worst_snr(&ref), w5 = worst_snr(&s5);
    double j5 = snr_range(&s5, 198656 - 4096, 198656 + 4096);
    double jr = fmin(snr_range(&ok, 198656 - 4096, 198656 + 4096), snr_range(&ref, 198656 - 4096, 198656 + 4096));
    printf("take-over: whole %.1f dB (stock %.1f, renderer %.1f); around frame 198656 %.1f dB (weaker source %.1f)\n",
           w5, ws, wr, j5, jr);
    CHECK(s5.n == ref.n && contiguous(&s5) && same(&s5, &ok, 0, ok.n / 2), "take-over stream: %d packets", s5.n);
    CHECK(w5 >= fmin(ws, wr) - 1.0 && j5 >= jr - 1.0, "take-over stream decodes worse than its sources");

    /* 5b (round 3): the same stalled renderer with the shipped waits: Engine goes on within seconds, not 20 s, and
     * the stream is still whole */
    se_wait_packet_ms = shipped_packet_ms, se_wait_end_ms = shipped_end_ms;
    double t5 = now_s();
    struct stream s5b = run(C_NO_TAIL, &ok, 0);
    double waited = now_s() - t5;
    se_wait_packet_ms = se_wait_end_ms = 400;
    printf("stalled renderer: Engine encoded the rest itself after %.1f s\n", waited);
    CHECK(s5b.n == ref.n && contiguous(&s5b), "stalled-renderer stream: %d packets", s5b.n);
    CHECK(waited < 5.0, "Engine waited %.1f s for a stalled renderer", waited);

    /* 6: a different frame count at the end: Engine's encoder makes the last packet */
    struct stream s6 = run(C_BAD_COUNT, &ok, 0);
    CHECK(s6.n == ref.n && contiguous(&s6) && same(&s6, &ok, 0, ref.n - 1) && !same(&s6, &ok, ref.n - 1, ref.n),
          "end mismatch stream: %d packets", s6.n);
    CHECK(worst_snr(&s6) >= fmin(ws, wr) - 1.0, "end take-over decodes worse than its sources");

    /* 7: a packet out of order: refused before anything was handed out: stock */
    struct stream s7 = run(C_BAD_PTS, &ok, 0);
    CHECK(s7.n == ref.n && same(&s7, &ref, 0, ref.n), "out-of-order packet was not refused");

    /* 8: a process that is not Engine's own child is refused */
    struct stream s8 = run(C_OK, &ok, 1);
    CHECK(same(&s8, &ref, 0, ref.n), "a stranger's packets were used");

    /* 9: other encoders are not touched: wrong thread name, or a stereo AAC encoder */
    prctl(PR_SET_NAME, "Recorder", 0, 0, 0);
    struct stream s9 = engine_writer(0);
    CHECK(same(&s9, &ref, 0, ref.n) && !st.ctx, "an encoder on another thread was taken");
    prctl(PR_SET_NAME, "StemRender", 0, 0, 0);
    AVCodecContext *two = avcodec_alloc_context3(avcodec_find_encoder(AV_CODEC_ID_AAC));
    two->channels = 2, two->channel_layout = AV_CH_LAYOUT_STEREO, two->sample_rate = RATE;
    two->sample_fmt = AV_SAMPLE_FMT_FLTP, two->bit_rate = 640000, two->time_base = (AVRational){1, RATE};
    assert(se_open2(two, two->codec, NULL, (void *)avcodec_open2, (void *)avcodec_send_frame,
                    (void *)avcodec_receive_packet, (void *)avcodec_free_context) == 0);
    CHECK(!st.ctx, "a stereo encoder was taken");
    avcodec_free_context(&two);

    /* 10: extradata parser: Engine's 4.4 PCE yes, FFmpeg 8's octagonal PCE no */
    static const uint8_t e44[] = {0x12, 0x00, 0x05, 0x08, 0x48, 0x00, 0x20, 0x08, 0xc8, 0x20, 0x0e};
    static const uint8_t e8[] = {0x12, 0x00, 0x05, 0x08, 0x0c, 0x00, 0x01, 0x08, 0xc8, 0x20, 0x0c};
    CHECK(se_engine_extradata(e44, sizeof e44, 44100) && !se_engine_extradata(e44, sizeof e44, 48000), "4.4 PCE");
    CHECK(!se_engine_extradata(e8, sizeof e8, 44100), "FFmpeg 8 PCE taken for Engine's");

    /* 11: aac2 post-window zeroed PCM frames: after the 2 s verification window passes under SE_SUB,
     * Engine receives zeroed placeholder frames (skipping PCM download) and still writes the renderer's
     * AAC packets bit-for-bit. */
    writer_zero_from = 2 * RATE;
    struct stream s11 = run(C_OK, &ok, 0);
    writer_zero_from = -1;
    CHECK(s11.n == ref.n && same(&s11, &ok, 0, s11.n) && contiguous(&s11),
          "aac2 post-window zeroed frames did not produce bit-exact renderer packets (%d packets)", s11.n);
    CHECK(worst_snr(&s11) >= wr - 0.1, "aac2 stream SNR dropped: %.1f vs %.1f", worst_snr(&s11), wr);

    printf("%s (%d failures)\n", failures ? "FAIL" : "PASS", failures);
    return failures != 0;
}
