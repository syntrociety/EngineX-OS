#ifndef SC_STREAM_OVERVIEW_H
#define SC_STREAM_OVERVIEW_H

#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <pthread.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

#define SC_STREAM_OV_MAGIC "EXOV1"
#define SC_STREAM_OV_HDR_LEN 17u
#define SC_STREAM_OV_RAW_LEN 3099u
#define SC_STREAM_OV_BINS 1024u
#define SC_STREAM_OV_MAX_ZLEN 16384u
#define SC_STREAM_OV_EDGE (64u << 10)
#define SC_STREAM_OV_SQLITE_DBCONFIG_ENABLE_TRIGGER 1003

#define SC_STREAM_OV_STATUS_OK 1
#define SC_STREAM_OV_STATUS_MISS 0
#define SC_STREAM_OV_STATUS_BAD -1
#define SC_STREAM_OV_STATUS_NO_AUDIO -2

// Overridden in unit tests.
static const char *sc_stream_ov_dir = "/run/enginex-stream-overview";
static const char *sc_stream_ov_downloads = "/data/downloads/TIDAL/";
static const char *sc_stream_ov_downloads_rel = "../../../../downloads/TIDAL/";

static uint32_t sc_ov_rotr32(uint32_t x, int n) { return (x >> n) | (x << (32 - n)); }

struct sc_ov_sha256 {
    uint32_t state[8];
    uint64_t count;
    unsigned char buf[64];
};

static void sc_ov_sha256_block(uint32_t s[8], const unsigned char b[64]) {
    static const uint32_t k[64] = {
        0x428a2f98u, 0x71374491u, 0xb5c0fbcfu, 0xe9b5dba5u, 0x3956c25bu, 0x59f111f1u, 0x923f82a4u, 0xab1c5ed5u,
        0xd807aa98u, 0x12835b01u, 0x243185beu, 0x550c7dc3u, 0x72be5d74u, 0x80deb1feu, 0x9bdc06a7u, 0xc19bf174u,
        0xe49b69c1u, 0xefbe4786u, 0x0fc19dc6u, 0x240ca1ccu, 0x2de92c6fu, 0x4a7484aau, 0x5cb0a9dcu, 0x76f988dau,
        0x983e5152u, 0xa831c66du, 0xb00327c8u, 0xbf597fc7u, 0xc6e00bf3u, 0xd5a79147u, 0x06ca6351u, 0x14292967u,
        0x27b70a85u, 0x2e1b2138u, 0x4d2c6dfcu, 0x53380d13u, 0x650a7354u, 0x766a0abbu, 0x81c2c92eu, 0x92722c85u,
        0xa2bfe8a1u, 0xa81a664bu, 0xc24b8b70u, 0xc76c51a3u, 0xd192e819u, 0xd6990624u, 0xf40e3585u, 0x106aa070u,
        0x19a4c116u, 0x1e376c08u, 0x2748774cu, 0x34b0bcb5u, 0x391c0cb3u, 0x4ed8aa4au, 0x5b9cca4fu, 0x682e6ff3u,
        0x748f82eeu, 0x78a5636fu, 0x84c87814u, 0x8cc70208u, 0x90befffau, 0xa4506cebu, 0xbef9a3f7u, 0xc67178f2u,
    };
    uint32_t w[64], a = s[0], c0 = s[1], c = s[2], d = s[3], e = s[4], f = s[5], g = s[6], h = s[7];
    for (int i = 0; i < 16; i++)
        w[i] = ((uint32_t)b[i * 4] << 24) | ((uint32_t)b[i * 4 + 1] << 16) | ((uint32_t)b[i * 4 + 2] << 8) | b[i * 4 + 3];
    for (int i = 16; i < 64; i++) {
        uint32_t s0 = sc_ov_rotr32(w[i - 15], 7) ^ sc_ov_rotr32(w[i - 15], 18) ^ (w[i - 15] >> 3);
        uint32_t s1 = sc_ov_rotr32(w[i - 2], 17) ^ sc_ov_rotr32(w[i - 2], 19) ^ (w[i - 2] >> 10);
        w[i] = w[i - 16] + s0 + w[i - 7] + s1;
    }
    for (int i = 0; i < 64; i++) {
        uint32_t S1 = sc_ov_rotr32(e, 6) ^ sc_ov_rotr32(e, 11) ^ sc_ov_rotr32(e, 25);
        uint32_t ch = (e & f) ^ ((~e) & g);
        uint32_t t1 = h + S1 + ch + k[i] + w[i];
        uint32_t S0 = sc_ov_rotr32(a, 2) ^ sc_ov_rotr32(a, 13) ^ sc_ov_rotr32(a, 22);
        uint32_t maj = (a & c0) ^ (a & c) ^ (c0 & c);
        uint32_t t2 = S0 + maj;
        h = g; g = f; f = e; e = d + t1; d = c; c = c0; c0 = a; a = t1 + t2;
    }
    s[0] += a; s[1] += c0; s[2] += c; s[3] += d; s[4] += e; s[5] += f; s[6] += g; s[7] += h;
}

static void sc_ov_sha256_init(struct sc_ov_sha256 *ctx) {
    static const uint32_t init[8] = {0x6a09e667u, 0xbb67ae85u, 0x3c6ef372u, 0xa54ff53au,
                                     0x510e527fu, 0x9b05688cu, 0x1f83d9abu, 0x5be0cd19u};
    memcpy(ctx->state, init, sizeof init);
    ctx->count = 0;
}

static void sc_ov_sha256_update(struct sc_ov_sha256 *ctx, const unsigned char *data, size_t len) {
    size_t idx = (size_t)(ctx->count & 63u);
    ctx->count += len;
    if (idx && idx + len >= 64u) {
        memcpy(ctx->buf + idx, data, 64u - idx);
        sc_ov_sha256_block(ctx->state, ctx->buf);
        data += 64u - idx;
        len -= 64u - idx;
        idx = 0;
    }
    while (len >= 64u) {
        sc_ov_sha256_block(ctx->state, data);
        data += 64u;
        len -= 64u;
    }
    if (len) memcpy(ctx->buf + idx, data, len);
}

static void sc_ov_sha256_hex(struct sc_ov_sha256 *ctx, char hex_out[65]) {
    uint64_t total_bits = ctx->count * 8u;
    unsigned char pad[64] = {0x80};
    size_t idx = (size_t)(ctx->count & 63u);
    size_t pad_len = idx < 56u ? 56u - idx : 120u - idx;
    sc_ov_sha256_update(ctx, pad, pad_len);
    unsigned char len_be[8];
    for (int i = 0; i < 8; i++) len_be[i] = (unsigned char)(total_bits >> (56 - 8 * i));
    sc_ov_sha256_update(ctx, len_be, 8);
    static const char digits[] = "0123456789abcdef";
    for (int i = 0; i < 8; i++) {
        for (int s = 28; s >= 0; s -= 4) *hex_out++ = digits[(ctx->state[i] >> s) & 15u];
    }
    *hex_out = '\0';
}

static uint32_t sc_ov_crc32(const unsigned char *data, size_t len) {
    uint32_t crc = 0xffffffffu;
    for (size_t i = 0; i < len; i++) {
        crc ^= data[i];
        for (int b = 0; b < 8; b++) crc = (crc >> 1) ^ (0xedb88320u & (uint32_t)(-(int32_t)(crc & 1u)));
    }
    return ~crc;
}

static uint32_t sc_ov_le32(const unsigned char *p) {
    return (uint32_t)p[0] | ((uint32_t)p[1] << 8) | ((uint32_t)p[2] << 16) | ((uint32_t)p[3] << 24);
}

static uint64_t sc_ov_be64(const unsigned char *p) {
    uint64_t v = 0;
    for (int i = 0; i < 8; i++) v = (v << 8) | p[i];
    return v;
}

static int sc_ov_pread_full(int fd, unsigned char *buf, size_t want, off_t off) {
    size_t got = 0;
    while (got < want) {
        ssize_t n = pread(fd, buf + got, want - got, off + (off_t)got);
        if (n < 0 && errno == EINTR) continue;
        if (n <= 0) return 0;
        got += (size_t)n;
    }
    return 1;
}

static int sc_stream_ov_ext_supported(const char *ext) {
    return !strcmp(ext, ".flac") || !strcmp(ext, ".mp3") || !strcmp(ext, ".wav") ||
           !strcmp(ext, ".aif") || !strcmp(ext, ".aiff") || !strcmp(ext, ".aifc") ||
           !strcmp(ext, ".ogg");
}

static int sc_stream_ov_parse_download_tail_ex(const char *key, int *supported_out, int *is_temp_out, int *bare_out) {
    if (supported_out) *supported_out = 0;
    if (is_temp_out) *is_temp_out = 0;
    if (bare_out) *bare_out = 0;
    if (!key || strspn(key, "0123456789abcdef") != 40) return 0;
    if (key[40] == '\0') {
        if (bare_out) *bare_out = 1;
        return 1;
    }
    if (key[40] != '.') return 0;
    const char *ext = key + 40;
    if (!ext[1] || strchr(ext + 1, '/') || strlen(key) >= 64u) return 0;
    if (is_temp_out) *is_temp_out = !strcmp(ext, ".temp");
    if (supported_out) *supported_out = sc_stream_ov_ext_supported(ext);
    return 1;
}

static int sc_stream_ov_parse_download_tail(const char *key, int *supported_out, int *is_temp_out) {
    int bare = 0;
    return sc_stream_ov_parse_download_tail_ex(key, supported_out, is_temp_out, &bare) && !bare;
}

// Returns pointer to 40 lowercase hex chars + extension if path is <prefix><40hex>.<audio-ext>, else NULL.
static const char *sc_stream_ov_download_key(const char *path, const char *prefix) {
    if (!path || !prefix) return NULL;
    size_t n = strlen(prefix);
    if (strncmp(path, prefix, n)) return NULL;
    const char *key = path + n;
    int supported = 0;
    return sc_stream_ov_parse_download_tail(key, &supported, NULL) && supported ? key : NULL;
}

static int sc_stream_ov_clean_path(const char *in, char *out, size_t cap) {
    if (!in || in[0] != '/' || cap < 2) return 0;
    size_t o = 0;
    const char *p = in;
    while (*p) {
        while (*p == '/') p++;
        if (!*p) break;
        const char *q = p;
        while (*q && *q != '/') q++;
        size_t len = (size_t)(q - p);
        if (len == 1 && p[0] == '.') {
            // Skip '.'
        } else if (len == 2 && p[0] == '.' && p[1] == '.') {
            while (o > 0 && out[o - 1] != '/') o--;
            if (o > 0) o--;
        } else {
            if (o + 1 + len + 1 > cap) return 0;
            out[o++] = '/';
            memcpy(out + o, p, len);
            o += len;
        }
        p = q;
    }
    if (o == 0) out[o++] = '/';
    out[o] = '\0';
    return 1;
}

// Resolve symlinks and collapse '.'/'..' even when the leaf (or parent) does not exist yet.
static int sc_stream_ov_resolve_path(const char *in, char *out, size_t cap) {
    if (!in || in[0] != '/' || cap < 2) return 0;
    char rp[PATH_MAX];
    if (realpath(in, rp)) {
        size_t n = strlen(rp);
        if (n + 1 > cap) return 0;
        memcpy(out, rp, n + 1);
        return 1;
    }
    char clean[PATH_MAX];
    if (!sc_stream_ov_clean_path(in, clean, sizeof clean)) return 0;
    if (realpath(clean, rp)) {
        size_t n = strlen(rp);
        if (n + 1 > cap) return 0;
        memcpy(out, rp, n + 1);
        return 1;
    }
    char prefix[PATH_MAX];
    strcpy(prefix, clean);
    for (char *slash = strrchr(prefix, '/'); slash && slash > prefix; slash = strrchr(prefix, '/')) {
        *slash = '\0';
        if (realpath(prefix, rp)) {
            const char *suffix = clean + (size_t)(slash - prefix);
            int n = !strcmp(rp, "/") ? snprintf(out, cap, "%s", suffix) : snprintf(out, cap, "%s%s", rp, suffix);
            return n > 0 && (size_t)n < cap;
        }
    }
    size_t n = strlen(clean);
    if (n + 1 > cap) return 0;
    memcpy(out, clean, n + 1);
    return 1;
}

// Resolves both path and sc_stream_ov_downloads identically (following symlinks even when the
// leaf does not exist yet). Returns 1 if the resolved path sits inside the resolved download
// directory, setting *supported_out if its leaf is <40hex>.<supported-audio-ext>.
static int sc_stream_ov_match_download(const char *path, char *resolved_out, size_t cap, int *supported_out) {
    if (supported_out) *supported_out = 0;
    if (!path || !sc_stream_ov_downloads || !*sc_stream_ov_downloads) return 0;
    char canon[PATH_MAX], dl_canon[PATH_MAX];
    const char *rpath = sc_stream_ov_resolve_path(path, canon, sizeof canon) ? canon : path;
    const char *dl_prefix = sc_stream_ov_downloads;
    if (sc_stream_ov_resolve_path(sc_stream_ov_downloads, dl_canon, sizeof dl_canon)) {
        size_t dlen = strlen(dl_canon);
        if (dlen + 1 < sizeof dl_canon && dl_canon[dlen - 1] != '/') {
            dl_canon[dlen] = '/';
            dl_canon[dlen + 1] = '\0';
        }
        dl_prefix = dl_canon;
    }
    size_t plen = strlen(dl_prefix);
    if (strncmp(rpath, dl_prefix, plen)) return 0;
    if (resolved_out && cap) {
        size_t rlen = strlen(rpath);
        if (rlen + 1 > cap) return 0;
        memcpy(resolved_out, rpath, rlen + 1);
    }
    if (sc_stream_ov_download_key(rpath, dl_prefix) && supported_out)
        *supported_out = 1;
    return 1;
}

// Matches relative DB paths from stm.db (../../../../downloads/TIDAL/),
// stream-save (../../../downloads/TIDAL/), or drive m.db (../../../data/downloads/TIDAL/),
// including Engine 5.3.0's extensionless drive path (../../../data/downloads/TIDAL/<40hex>),
// plus sc_stream_ov_downloads_rel overrides in unit tests.
static const char *sc_stream_ov_rel_key_ex(const char *path, int *supported_out, int *is_temp_out, int *bare_out) {
    if (supported_out) *supported_out = 0;
    if (is_temp_out) *is_temp_out = 0;
    if (bare_out) *bare_out = 0;
    if (!path) return NULL;
    if (sc_stream_ov_downloads_rel) {
        size_t n = strlen(sc_stream_ov_downloads_rel);
        if (n && !strncmp(path, sc_stream_ov_downloads_rel, n)) {
            const char *tail = path + n;
            if (sc_stream_ov_parse_download_tail_ex(tail, supported_out, is_temp_out, bare_out)) return tail;
        }
    }
    const char *p = path;
    int ups = 0;
    while (!strncmp(p, "../", 3)) {
        p += 3;
        ups++;
    }
    if (ups < 1) return NULL;
    if (!strncmp(p, "data/", 5)) p += 5;
    if (strncmp(p, "downloads/TIDAL/", 16)) return NULL;
    const char *key = p + 16;
    return sc_stream_ov_parse_download_tail_ex(key, supported_out, is_temp_out, bare_out) ? key : NULL;
}

static inline const char *sc_stream_ov_rel_key(const char *path, int *supported_out, int *is_temp_out) {
    int bare = 0;
    const char *key = sc_stream_ov_rel_key_ex(path, supported_out, is_temp_out, &bare);
    return bare ? NULL : key;
}

// Resolves a bare 40-hex hash (Engine 5.3.0 drive m.db path without extension) to the
// existing download file under sc_stream_ov_downloads. Returns 1 if a supported file exists,
// -1 if an unsupported audio file (.mp4/.m4a/.aac) exists, or 0 if no download is present.
static inline int sc_stream_ov_resolve_bare_hash(const char *hash40, char *out, size_t cap) {
    static const char *const supported_exts[] = {".flac", ".mp3", ".wav", ".aif", ".aiff", ".aifc", ".ogg"};
    static const char *const unsupported_exts[] = {".mp4", ".m4a", ".aac"};
    if (!hash40 || !sc_stream_ov_downloads || !out || cap < 2) return 0;
    struct stat st;
    for (size_t i = 0; i < sizeof supported_exts / sizeof *supported_exts; i++) {
        if (snprintf(out, cap, "%s%s%s", sc_stream_ov_downloads, hash40, supported_exts[i]) < (int)cap &&
            !stat(out, &st) && S_ISREG(st.st_mode))
            return 1;
    }
    for (size_t i = 0; i < sizeof unsupported_exts / sizeof *unsupported_exts; i++) {
        if (snprintf(out, cap, "%s%s%s", sc_stream_ov_downloads, hash40, unsupported_exts[i]) < (int)cap &&
            !stat(out, &st) && S_ISREG(st.st_mode))
            return -1;
    }
    return 0;
}

// Hashes uint64_le(size) || head_64k [|| tail_64k if size > 64 KiB].
static int sc_stream_ov_fingerprint(const char *path, char hex_out[65]) {
    int fd = open(path, O_RDONLY | O_CLOEXEC);
    if (fd < 0) return 0;
    struct stat st;
    if (fstat(fd, &st) || !S_ISREG(st.st_mode) || st.st_size < 0) {
        close(fd);
        return 0;
    }
    uint64_t size = (uint64_t)st.st_size;
    unsigned char len_le[8];
    for (int i = 0; i < 8; i++) len_le[i] = (unsigned char)(size >> (8 * i));

    struct sc_ov_sha256 sha;
    sc_ov_sha256_init(&sha);
    sc_ov_sha256_update(&sha, len_le, 8);

    unsigned char *buf = malloc(SC_STREAM_OV_EDGE);
    if (!buf) {
        close(fd);
        return 0;
    }
    size_t first = size < SC_STREAM_OV_EDGE ? (size_t)size : SC_STREAM_OV_EDGE;
    if (first > 0) {
        if (!sc_ov_pread_full(fd, buf, first, 0)) {
            free(buf);
            close(fd);
            return 0;
        }
        sc_ov_sha256_update(&sha, buf, first);
    }
    if (size > SC_STREAM_OV_EDGE) {
        if (!sc_ov_pread_full(fd, buf, SC_STREAM_OV_EDGE, (off_t)(size - SC_STREAM_OV_EDGE))) {
            free(buf);
            close(fd);
            return 0;
        }
        sc_ov_sha256_update(&sha, buf, SC_STREAM_OV_EDGE);
    }
    free(buf);
    close(fd);
    sc_ov_sha256_hex(&sha, hex_out);
    return 1;
}

static int sc_stream_ov_validate_raw(const unsigned char *raw) {
    if (sc_ov_be64(raw) != SC_STREAM_OV_BINS || sc_ov_be64(raw + 8) != SC_STREAM_OV_BINS) return 0;
    uint64_t step_bits = sc_ov_be64(raw + 16);
    uint64_t exp = (step_bits >> 52) & 0x7ffu;
    if ((step_bits >> 63) || exp == 0x7ffu || !step_bits) return 0; // require positive finite double without libm
    unsigned char maxb[3] = {0, 0, 0};
    for (size_t i = 0; i < SC_STREAM_OV_BINS; i++) {
        for (int c = 0; c < 3; c++) {
            unsigned char v = raw[24 + i * 3 + (size_t)c];
            if (v > 127) return 0;
            if (v > maxb[c]) maxb[c] = v;
        }
    }
    const unsigned char *trl = raw + SC_STREAM_OV_RAW_LEN - 3;
    return trl[0] == maxb[0] && trl[1] == maxb[1] && trl[2] == maxb[2];
}

// Validates an incremental OA_OVERVIEW chunk header emitted by OfflineAnalyzer
// (>Q(chunk_bins) >Q(total_bins=1024) >d(step) + chunk_bins*3 + 3-byte trailer)
// without buffering chunks, so stock progressive drawing reaches Engine live.
static int sc_stream_ov_chunk_bins(const unsigned char *data, size_t len, size_t seen_bins, size_t *chunk_bins_out) {
    if (!data || len < 27u) return 0;
    uint64_t chunk_n = sc_ov_be64(data);
    uint64_t total_n = sc_ov_be64(data + 8);
    if (total_n != SC_STREAM_OV_BINS || chunk_n == 0 || chunk_n > SC_STREAM_OV_BINS) return 0;
    if (len != 24u + (size_t)chunk_n * 3u + 3u) return 0;
    if (seen_bins + (size_t)chunk_n > SC_STREAM_OV_BINS) return 0;
    if (chunk_bins_out) *chunk_bins_out = (size_t)chunk_n;
    return 1;
}

typedef int (*sc_ov_uncompress2_fn)(unsigned char *, unsigned long *, const unsigned char *, unsigned long *);

static sc_ov_uncompress2_fn sc_stream_ov_uncompress2(void) {
    static sc_ov_uncompress2_fn cached;
    sc_ov_uncompress2_fn fn = __atomic_load_n(&cached, __ATOMIC_ACQUIRE);
    if (fn) return fn;
#ifdef RTLD_DEFAULT
    fn = (sc_ov_uncompress2_fn)dlsym(RTLD_DEFAULT, "uncompress2");
#endif
    if (!fn) {
        void *h = dlopen("libz.so.1", RTLD_LAZY | RTLD_LOCAL);
        if (h) fn = (sc_ov_uncompress2_fn)dlsym(h, "uncompress2");
    }
    if (fn) __atomic_store_n(&cached, fn, __ATOMIC_RELEASE);
    return fn;
}

static int sc_stream_ov_verify_z(const unsigned char *raw, const unsigned char *z, size_t z_len) {
    if (!raw || !z || z_len <= 6u || z_len > SC_STREAM_OV_MAX_ZLEN) return 0;
    // Qt qCompress prefix: 4-byte BE uncompressed size (3099 = 0x00000c1b) followed by zlib header.
    if (z[0] != 0 || z[1] != 0 || z[2] != 0x0c || z[3] != 0x1b) return 0;
    if ((z[4] & 0x0fu) != 8u || ((((uint16_t)z[4] << 8) | z[5]) % 31u) != 0) return 0;
    sc_ov_uncompress2_fn fn = sc_stream_ov_uncompress2();
    if (!fn) return 0;
    unsigned char out[SC_STREAM_OV_RAW_LEN];
    unsigned long dst_len = sizeof out;
    unsigned long src_len = (unsigned long)(z_len - 4u);
    if (fn(out, &dst_len, z + 4u, &src_len) != 0) return 0;
    if (dst_len != SC_STREAM_OV_RAW_LEN || src_len != (unsigned long)(z_len - 4u)) return 0;
    return memcmp(out, raw, SC_STREAM_OV_RAW_LEN) == 0;
}

static int sc_stream_ov_parse(const unsigned char *buf, size_t len, const unsigned char **raw_out,
                                const unsigned char **z_out, size_t *z_len_out) {
    if (!buf || len < SC_STREAM_OV_HDR_LEN + SC_STREAM_OV_RAW_LEN + 6u) return 0;
    if (memcmp(buf, SC_STREAM_OV_MAGIC, 5)) return 0;
    uint32_t raw_len = sc_ov_le32(buf + 5);
    uint32_t z_len = sc_ov_le32(buf + 9);
    uint32_t want_crc = sc_ov_le32(buf + 13);
    if (raw_len != SC_STREAM_OV_RAW_LEN || z_len <= 6u || z_len > SC_STREAM_OV_MAX_ZLEN) return 0;
    if ((size_t)SC_STREAM_OV_HDR_LEN + (size_t)raw_len + (size_t)z_len != len) return 0;
    const unsigned char *payload = buf + SC_STREAM_OV_HDR_LEN;
    if (sc_ov_crc32(payload, (size_t)raw_len + (size_t)z_len) != want_crc) return 0;
    if (!sc_stream_ov_validate_raw(payload)) return 0;
    const unsigned char *z = payload + raw_len;
    if (!sc_stream_ov_verify_z(payload, z, (size_t)z_len)) return 0;
    if (raw_out) *raw_out = payload;
    if (z_out) *z_out = z;
    if (z_len_out) *z_len_out = z_len;
    return 1;
}

// Non-blocking read of <dir>/<fp>.ov. Returns malloc'd buffer on valid EXOV1,
// setting *status_out = SC_STREAM_OV_STATUS_OK (1). On missing/late sidecar returns
// NULL with MISS (0), on unreadable/corrupt sidecar BAD (-1), and on missing audio NO_AUDIO (-2).
static unsigned char *sc_stream_ov_load(const char *audio_path, const unsigned char **raw_out,
                                        const unsigned char **z_out, size_t *z_len_out, int *status_out) {
    if (status_out) *status_out = SC_STREAM_OV_STATUS_MISS;
    char resolved_audio[PATH_MAX];
    int supported = 0;
    if (!sc_stream_ov_match_download(audio_path, resolved_audio, sizeof resolved_audio, &supported) || !supported)
        return NULL;
    char fp[65];
    if (!sc_stream_ov_fingerprint(resolved_audio, fp)) {
        if (status_out) *status_out = SC_STREAM_OV_STATUS_NO_AUDIO;
        return NULL;
    }
    char sidecar[PATH_MAX];
    if (snprintf(sidecar, sizeof sidecar, "%s/%s.ov", sc_stream_ov_dir, fp) >= (int)sizeof sidecar) return NULL;
    int fd = open(sidecar, O_RDONLY | O_CLOEXEC | O_NOFOLLOW | O_NONBLOCK);
    if (fd < 0) {
        if (status_out && errno != ENOENT) *status_out = SC_STREAM_OV_STATUS_BAD;
        return NULL;
    }
    struct stat st;
    unsigned char *buf = NULL;
    size_t size = 0, got = 0;
    if (!fstat(fd, &st) && S_ISREG(st.st_mode) &&
        st.st_size >= (off_t)(SC_STREAM_OV_HDR_LEN + SC_STREAM_OV_RAW_LEN + 6u) &&
        st.st_size <= (off_t)(SC_STREAM_OV_HDR_LEN + SC_STREAM_OV_RAW_LEN + SC_STREAM_OV_MAX_ZLEN)) {
        size = (size_t)st.st_size;
        buf = malloc(size);
        while (buf && got < size) {
            ssize_t n = read(fd, buf + got, size - got);
            if (n < 0 && errno == EINTR) continue;
            if (n <= 0) break;
            got += (size_t)n;
        }
    }
    close(fd);
    if (!buf || got != size || !sc_stream_ov_parse(buf, size, raw_out, z_out, z_len_out)) {
        free(buf);
        if (status_out) *status_out = SC_STREAM_OV_STATUS_BAD;
        return NULL;
    }
    if (status_out) *status_out = SC_STREAM_OV_STATUS_OK;
    return buf;
}

static int sc_stream_ov_read_raw(const char *audio_path, unsigned char raw_out[SC_STREAM_OV_RAW_LEN], int *status_out) {
    const unsigned char *raw = NULL;
    unsigned char *buf = sc_stream_ov_load(audio_path, &raw, NULL, NULL, status_out);
    if (!buf) return 0;
    memcpy(raw_out, raw, SC_STREAM_OV_RAW_LEN);
    free(buf);
    return 1;
}

struct sc_stream_ov_sqlite {
    int (*exec)(void *, const char *, int (*)(void *, int, char **, char **), void *, char **);
    const char *(*filename)(void *, const char *);
    int (*db_readonly)(void *, const char *);
    int (*db_config)(void *, int, ...);
    void *(*db_mutex)(void *);
    void (*mutex_enter)(void *);
    void (*mutex_leave)(void *);
};

struct sc_stream_ov_row {
    int ok;
    int unsupported_ext;
    int bare_hash;
    char key_ext[64];
    char uri[128];
    char path[256];
    char *label;
};

static inline char *sc_ov_hex_append(char *dst, const unsigned char *src, size_t len) {
    static const char digits[] = "0123456789abcdef";
    for (size_t i = 0; i < len; i++) {
        *dst++ = digits[src[i] >> 4];
        *dst++ = digits[src[i] & 15];
    }
    *dst = '\0';
    return dst;
}

static inline int sc_stream_ov_row_cb(void *arg, int n, char **v, char **names) {
    (void)names;
    struct sc_stream_ov_row *row = arg;
    if (n != 4 || !v[0] || !v[2] || !v[3] || v[3][0] != '1') return 0;
    if (strncmp(v[0], "streaming://TIDAL/Track/", 24) || v[0][24] < '0' || v[0][24] > '9') return 0;
    if (v[1] && !strncmp(v[1], "rekordbox [", 11)) return 0;
    size_t ulen = strlen(v[0]), plen = strlen(v[2]);
    if (ulen >= sizeof row->uri || plen >= sizeof row->path) return 0;
    int supported = 0, is_temp = 0, bare = 0;
    const char *key = sc_stream_ov_rel_key_ex(v[2], &supported, &is_temp, &bare);
    if (!key || is_temp) return 0;
    const char *lbl = v[1] ? v[1] : "";
    size_t llen = strlen(lbl);
    char *lcopy = malloc(llen + 1u);
    if (!lcopy) return 0;
    memcpy(lcopy, lbl, llen + 1u);
    free(row->label);
    row->label = lcopy;
    memcpy(row->uri, v[0], ulen + 1u);
    memcpy(row->path, v[2], plen + 1u);
    snprintf(row->key_ext, sizeof row->key_ext, "%s", key);
    row->bare_hash = bare;
    if (bare || supported) row->ok = 1;
    else row->unsupported_ext = 1;
    return 0;
}

struct sc_stream_ov_pair {
    int first;
    int second;
};

static inline int sc_stream_ov_pair_cb(void *arg, int n, char **v, char **names) {
    (void)names;
    struct sc_stream_ov_pair *p = arg;
    if (n == 2) {
        p->first = v[0] && !strcmp(v[0], "1");
        p->second = v[1] && !strcmp(v[1], "1");
    }
    return 0;
}

// Upgrades an already-analyzed streamed track's overviewWaveFormData in stm.db or
// a selected storage drive's m.db when OfflineAnalyzer was skipped or ran RGB-only.
// Scoped to armhf Engine builds (5.3.0 / 5.3.0-sclive4) via the SQLite bind hook;
// AZ04 (5.3.0-az04) uses Stage 2 OfflineAnalyzer swap only and does not invoke this.
// Suppresses SQLite triggers on the connection under db_mutex so ONLY main.PerformanceData
// .overviewWaveFormData changes (leaving Track.lastEditTime and origin fields untouched),
// and rechecks main.Track (uri, label, path) in the same UPDATE statement.
#define SC_STREAM_OV_NEG_TTL_MS 500LL

static pthread_mutex_t sc_stream_ov_dir_mu = PTHREAD_MUTEX_INITIALIZER;
static char sc_stream_ov_last_dir[PATH_MAX];
static char sc_stream_ov_last_dl[PATH_MAX];
static char sc_stream_ov_last_db[PATH_MAX];
static int64_t sc_stream_ov_neg_until_ms;

static inline void sc_stream_ov_invalidate_neg_cache(void) {
    pthread_mutex_lock(&sc_stream_ov_dir_mu);
    sc_stream_ov_neg_until_ms = 0;
    sc_stream_ov_last_db[0] = '\0';
    pthread_mutex_unlock(&sc_stream_ov_dir_mu);
}

static inline int sc_stream_ov_dirs_present_for(const char *db_path) {
    const char *dir = sc_stream_ov_dir ? sc_stream_ov_dir : "";
    const char *dl = sc_stream_ov_downloads ? sc_stream_ov_downloads : "";
    const char *db_safe = db_path ? db_path : "";
    struct timespec ts;
    int have_clock = clock_gettime(CLOCK_MONOTONIC, &ts) == 0;
    int64_t now_ms = have_clock ? ((int64_t)ts.tv_sec * 1000LL + (int64_t)(ts.tv_nsec / 1000000L)) : 0;

    if (have_clock) {
        pthread_mutex_lock(&sc_stream_ov_dir_mu);
        if (sc_stream_ov_neg_until_ms > 0 && now_ms < sc_stream_ov_neg_until_ms &&
            !strcmp(sc_stream_ov_last_dir, dir) && !strcmp(sc_stream_ov_last_dl, dl) &&
            !strcmp(sc_stream_ov_last_db, db_safe)) {
            pthread_mutex_unlock(&sc_stream_ov_dir_mu);
            return 0;
        }
        pthread_mutex_unlock(&sc_stream_ov_dir_mu);
    }

    struct stat st;
    if ((dir[0] && !stat(dir, &st)) || (dl[0] && !stat(dl, &st))) {
        pthread_mutex_lock(&sc_stream_ov_dir_mu);
        sc_stream_ov_neg_until_ms = 0;
        pthread_mutex_unlock(&sc_stream_ov_dir_mu);
        return 1;
    }

    if (have_clock) {
        pthread_mutex_lock(&sc_stream_ov_dir_mu);
        snprintf(sc_stream_ov_last_dir, sizeof sc_stream_ov_last_dir, "%s", dir);
        snprintf(sc_stream_ov_last_dl, sizeof sc_stream_ov_last_dl, "%s", dl);
        snprintf(sc_stream_ov_last_db, sizeof sc_stream_ov_last_db, "%s", db_safe);
        sc_stream_ov_neg_until_ms = now_ms + SC_STREAM_OV_NEG_TTL_MS;
        pthread_mutex_unlock(&sc_stream_ov_dir_mu);
    }
    return 0;
}

static inline int sc_stream_ov_dirs_present(void) {
    return sc_stream_ov_dirs_present_for(NULL);
}

static inline const char *sc_stream_ov_fill_track(const struct sc_stream_ov_sqlite *q, void *db, long long track,
                                                  char *audio_out, size_t audio_cap) {
    if (audio_out && audio_cap) audio_out[0] = '\0';
    if (!q || !q->exec || !q->filename || !db || track <= 0) return NULL;
    const char *main_path = q->filename(db, "main");
    if (main_path && !strncmp(main_path, "net://", 6)) return NULL;
    if (!sc_stream_ov_dirs_present_for(main_path)) return NULL;

    const char *result = NULL;
    unsigned char *buf = NULL;
    char *z_hex = NULL, *id_pred = NULL, *sql = NULL;
    struct sc_stream_ov_row row = {.ok = 0};

    char query[256];
    snprintf(query, sizeof query,
             "SELECT t.uri, coalesce(t.label,''), t.path, p.trackData IS NOT NULL "
             "FROM main.Track t JOIN main.PerformanceData p ON p.trackId = t.id WHERE t.id = %lld",
             track);
    if (q->exec(db, query, sc_stream_ov_row_cb, &row, NULL) || (!row.ok && !row.unsupported_ext)) goto done;

    char audio_path[PATH_MAX];
    if (row.bare_hash) {
        int found = sc_stream_ov_resolve_bare_hash(row.key_ext, audio_path, sizeof audio_path);
        if (found < 0) {
            if (audio_out && audio_cap) snprintf(audio_out, audio_cap, "%s", audio_path);
            result = "stream-ov-db-skip-ext";
            goto done;
        }
        if (found == 0) {
            if (audio_out && audio_cap) snprintf(audio_out, audio_cap, "%s%s", sc_stream_ov_downloads, row.key_ext);
            result = "stream-ov-db-wait";
            goto done;
        }
    } else if (snprintf(audio_path, sizeof audio_path, "%s%s", sc_stream_ov_downloads, row.key_ext) >= (int)sizeof audio_path) {
        goto done;
    }
    if (audio_out && audio_cap) {
        size_t alen = strlen(audio_path);
        if (alen >= audio_cap) alen = audio_cap - 1;
        memcpy(audio_out, audio_path, alen);
        audio_out[alen] = '\0';
    }
    if (row.unsupported_ext) { result = "stream-ov-db-skip-ext"; goto done; }
    if (q->db_readonly && q->db_readonly(db, "main") > 0) { result = "stream-ov-db-ro"; goto done; }

    char ready[PATH_MAX];
    if (snprintf(ready, sizeof ready, "%s/.ready", sc_stream_ov_dir) >= (int)sizeof ready) goto done;
    struct stat st;
    if (stat(ready, &st)) {
        result = stat(audio_path, &st) ? "stream-ov-db-wait" : "stream-ov-db-miss";
        goto done;
    }

    const unsigned char *z = NULL;
    size_t z_len = 0;
    int status = SC_STREAM_OV_STATUS_MISS;
    buf = sc_stream_ov_load(audio_path, NULL, &z, &z_len, &status);
    if (!buf) {
        if (status == SC_STREAM_OV_STATUS_NO_AUDIO) result = "stream-ov-db-wait";
        else result = (status == SC_STREAM_OV_STATUS_BAD) ? "stream-ov-db-bad" : "stream-ov-db-miss";
        goto done;
    }

    size_t ulen = strlen(row.uri), llen = strlen(row.label), plen = strlen(row.path);
    z_hex = malloc(2u * z_len + 1u);
    id_pred = malloc(160u + 2u * (ulen + llen + plen));
    if (!z_hex || !id_pred) { result = "stream-ov-db-err"; goto done; }
    sc_ov_hex_append(z_hex, z, z_len);
    char *ip = id_pred + sprintf(id_pred, "CAST(t.uri AS BLOB) = X'");
    ip = sc_ov_hex_append(ip, (const unsigned char *)row.uri, ulen);
    ip += sprintf(ip, "' AND CAST(coalesce(t.label,'') AS BLOB) = X'");
    ip = sc_ov_hex_append(ip, (const unsigned char *)row.label, llen);
    ip += sprintf(ip, "' AND CAST(t.path AS BLOB) = X'");
    ip = sc_ov_hex_append(ip, (const unsigned char *)row.path, plen);
    *ip++ = '\'';
    *ip = '\0';
    size_t id_len = (size_t)(ip - id_pred);

    size_t sql_cap = 768u + 6u * z_len + 2u * id_len;
    sql = malloc(sql_cap);
    if (!sql) { result = "stream-ov-db-err"; goto done; }

    // Read-only pre-check: avoid toggling db_config or taking a write lock when the row
    // is already upgraded or its identity already changed during sidecar I/O.
    snprintf(sql, sql_cap,
             "SELECT EXISTS(SELECT 1 FROM main.PerformanceData p JOIN main.Track t ON t.id = p.trackId "
             "WHERE p.trackId = %lld AND p.trackData IS NOT NULL AND p.overviewWaveFormData = X'%s' AND %s), "
             "EXISTS(SELECT 1 FROM main.PerformanceData p JOIN main.Track t ON t.id = p.trackId "
             "WHERE p.trackId = %lld AND p.trackData IS NOT NULL AND %s)",
             track, z_hex, id_pred, track, id_pred);
    struct sc_stream_ov_pair pre = {0, 0};
    if (q->exec(db, sql, sc_stream_ov_pair_cb, &pre, NULL)) { result = "stream-ov-db-err"; goto done; }
    if (pre.first) { result = "stream-ov-db-current"; goto done; }
    if (!pre.second) goto done;

    // Require connection-scoped trigger suppression so Track.lastEditTime and origin repair
    // triggers never fire on an overview-only fill.
    if (!q->db_config) { result = "stream-ov-db-err"; goto done; }

    snprintf(sql, sql_cap,
             "UPDATE main.PerformanceData SET overviewWaveFormData = X'%s' "
             "WHERE trackId = %lld AND trackData IS NOT NULL AND overviewWaveFormData IS NOT X'%s' "
             "AND EXISTS(SELECT 1 FROM main.Track t WHERE t.id = %lld AND %s); "
             "SELECT changes(), EXISTS(SELECT 1 FROM main.PerformanceData p JOIN main.Track t ON t.id = p.trackId "
             "WHERE p.trackId = %lld AND p.trackData IS NOT NULL AND p.overviewWaveFormData = X'%s' AND %s)",
             z_hex, track, z_hex, track, id_pred, track, z_hex, id_pred);

    void *mtx = q->db_mutex ? q->db_mutex(db) : NULL;
    if (mtx && q->mutex_enter) q->mutex_enter(mtx);
    int prev_trig = 1, cur_trig = 1, disabled = 0;
    int err = q->db_config(db, SC_STREAM_OV_SQLITE_DBCONFIG_ENABLE_TRIGGER, -1, &prev_trig);
    if (!err && prev_trig) {
        err = q->db_config(db, SC_STREAM_OV_SQLITE_DBCONFIG_ENABLE_TRIGGER, 0, &cur_trig);
        if (!err && cur_trig == 0) disabled = 1;
        else if (!err) err = 1;
    }
    struct sc_stream_ov_pair wr = {0, 0};
    if (!err) err = q->exec(db, sql, sc_stream_ov_pair_cb, &wr, NULL);
    if (disabled) (void)q->db_config(db, SC_STREAM_OV_SQLITE_DBCONFIG_ENABLE_TRIGGER, 1, NULL);
    if (mtx && q->mutex_leave) q->mutex_leave(mtx);

    if (err) result = "stream-ov-db-err";
    else if (wr.first) result = "stream-ov-db-swap";
    else if (wr.second) result = "stream-ov-db-current";

done:
    free(sql);
    free(id_pred);
    free(z_hex);
    free(buf);
    free(row.label);
    return result;
}

// Validates that replay_path is a regular EXPF v1 file containing a valid 3099-byte
// 1024-bin peak overview in part 2 (magic, version 1, finite BPM in (0, 1000),
// exact 3-part lengths, trackData >= 20, beatData >= 4, overview == 3099 and valid).
static inline int sc_stream_ov_expf_valid(const char *replay_path) {
    if (!replay_path || !*replay_path) return 0;
    int fd = open(replay_path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW | O_NONBLOCK);
    if (fd < 0) return 0;
    struct stat st;
    int ok = 0;
    if (!fstat(fd, &st) && S_ISREG(st.st_mode) && st.st_size >= 28 && st.st_size <= (16 << 20)) {
        size_t size = (size_t)st.st_size, got = 0;
        unsigned char *b = malloc(size);
        while (b && got < size) {
            ssize_t n = read(fd, b + got, size - got);
            if (n < 0 && errno == EINTR) continue;
            if (n <= 0) break;
            got += (size_t)n;
        }
        if (b && got == size && !memcmp(b, "EXPF", 4)) {
            uint32_t ver = 0, len[3] = {0, 0, 0};
            double bpm = 0;
            memcpy(&ver, b + 4, 4);
            memcpy(&bpm, b + 8, 8);
            if (ver == 1 && bpm > 0 && bpm < 1000) {
                size_t off = 16, part_off[3] = {0, 0, 0};
                int parts_ok = 1;
                for (int i = 0; i < 3; i++) {
                    if (size - off < 4) { parts_ok = 0; break; }
                    memcpy(&len[i], b + off, 4);
                    off += 4;
                    part_off[i] = off;
                    if (len[i] > size - off) { parts_ok = 0; break; }
                    off += len[i];
                }
                if (parts_ok && off == size && len[0] >= 20 && len[1] >= 4 &&
                    len[2] == SC_STREAM_OV_RAW_LEN && sc_stream_ov_validate_raw(b + part_off[2]))
                    ok = 1;
            }
        }
        free(b);
    }
    close(fd);
    return ok;
}

static inline int sc_stream_ov_replay_fp(const char *audio_path, char fp_out[65]) {
    char resolved[PATH_MAX];
    int supported = 0;
    if (!sc_stream_ov_match_download(audio_path, resolved, sizeof resolved, &supported) || !supported) return 0;
    return sc_stream_ov_fingerprint(resolved, fp_out);
}

// Parse "<trackId>\t<downloadPath>" for the 5.3.0 AnalysisQueue socket.
// Strictly accepts only supported audio files inside sc_stream_ov_downloads.
static inline int sc_stream_ov_replay_parse(const char *msg, size_t len, long long *track_id,
                                            char *resolved_out, size_t path_cap) {
    if (!msg || !len || !track_id || !resolved_out || path_cap < 2) return 0;
    if (memchr(msg, '\0', len)) return 0;
    const char *tab = memchr(msg, '\t', len);
    if (!tab || tab == msg) return 0;
    unsigned long long v = 0;
    for (const char *p = msg; p < tab; p++) {
        if (*p < '0' || *p > '9') return 0;
        unsigned d = (unsigned)(*p - '0');
        if (v > ((unsigned long long)LLONG_MAX - d) / 10ULL) return 0;
        v = v * 10ULL + d;
    }
    if (v == 0) return 0;
    size_t plen = len - (size_t)(tab - msg) - 1;
    if (!plen || plen >= PATH_MAX) return 0;
    char raw[PATH_MAX];
    memcpy(raw, tab + 1, plen);
    raw[plen] = '\0';
    for (size_t i = 0; i < plen; i++) {
        if ((unsigned char)raw[i] < 0x20) return 0;
    }
    int supported = 0;
    if (!sc_stream_ov_match_download(raw, resolved_out, path_cap, &supported) || !supported) return 0;
    *track_id = (long long)v;
    return 1;
}

static inline int sc_stream_ov_replay_ready(const char *audio_path) {
    char fp[65], arm[PATH_MAX], replay[PATH_MAX];
    struct stat st;
    if (!sc_stream_ov_replay_fp(audio_path, fp)) return 0;
    if (snprintf(arm, sizeof arm, "%s/%s.replay.arm", sc_stream_ov_dir, fp) >= (int)sizeof arm ||
        snprintf(replay, sizeof replay, "%s/%s.replay", sc_stream_ov_dir, fp) >= (int)sizeof replay)
        return 0;
    return !lstat(arm, &st) && S_ISREG(st.st_mode) && sc_stream_ov_expf_valid(replay);
}

// Atomically moves <dir>/<fp>.replay.arm -> <dir>/<fp>.replay.run when Engine's
// AnalysisQueue starts an in-place overview replay for a streamed track.
static inline int sc_stream_ov_replay_arm(const char *audio_path) {
    char fp[65], arm[PATH_MAX], run[PATH_MAX], replay[PATH_MAX];
    struct stat st;
    if (!sc_stream_ov_replay_fp(audio_path, fp)) return 0;
    if (snprintf(arm, sizeof arm, "%s/%s.replay.arm", sc_stream_ov_dir, fp) >= (int)sizeof arm ||
        snprintf(run, sizeof run, "%s/%s.replay.run", sc_stream_ov_dir, fp) >= (int)sizeof run ||
        snprintf(replay, sizeof replay, "%s/%s.replay", sc_stream_ov_dir, fp) >= (int)sizeof replay)
        return 0;
    if (!sc_stream_ov_expf_valid(replay)) return 0;
    return !lstat(arm, &st) && S_ISREG(st.st_mode) && !rename(arm, run);
}

// Consumes one-shot <dir>/<fp>.replay.run in OfflineAnalyzer and returns <dir>/<fp>.replay.
static inline int sc_stream_ov_replay_consume(const char *audio_path, char *replay_out, size_t replay_cap) {
    char fp[65], run[PATH_MAX];
    struct stat st;
    if (!replay_out || replay_cap < 2 || !sc_stream_ov_replay_fp(audio_path, fp)) return 0;
    if (snprintf(run, sizeof run, "%s/%s.replay.run", sc_stream_ov_dir, fp) >= (int)sizeof run ||
        snprintf(replay_out, replay_cap, "%s/%s.replay", sc_stream_ov_dir, fp) >= (int)replay_cap)
        return 0;
    return !lstat(run, &st) && S_ISREG(st.st_mode) && !unlink(run);
}

#endif
