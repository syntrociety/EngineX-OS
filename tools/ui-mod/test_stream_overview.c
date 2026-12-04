// Unit tests for OfflineAnalyzer stream overview peak swap and Engine next-load fallback:
//   cc -O2 -Wall -Wextra -Itools/ui-mod tools/ui-mod/test_stream_overview.c -lsqlite3 -ldl -lpthread -lm -o out/test_stream_overview
#define ENGINE_UI_HOOK_TEST
int hook_test_engine;
#include "engine_ui_hook.c"
#include <assert.h>
#include <stdarg.h>
#include <sqlite3.h>

static const char *fake_db_name_override;
static int fake_db_ro_override;

static int ov_exec(void *db, const char *sql, int (*row)(void *, int, char **, char **), void *arg, char **err) {
    return sqlite3_exec(db, sql, row, arg, err);
}
static const char *ov_main(void *db, const char *name) {
    return fake_db_name_override ? fake_db_name_override : sqlite3_db_filename(db, name);
}
static int ov_ro(void *db, const char *name) {
    (void)db;
    (void)name;
    return fake_db_ro_override;
}
#ifdef SC_STREAM_OV_SQLITE_DBCONFIG_ENABLE_TRIGGER
static int ov_db_config(void *db, int op, ...) {
    va_list ap;
    va_start(ap, op);
    int v = va_arg(ap, int);
    int *out = va_arg(ap, int *);
    va_end(ap);
    return sqlite3_db_config(db, op, v, out);
}
static void *ov_db_mutex(void *db) { return sqlite3_db_mutex(db); }
static void ov_mutex_enter(void *m) { sqlite3_mutex_enter((sqlite3_mutex *)m); }
static void ov_mutex_leave(void *m) { sqlite3_mutex_leave((sqlite3_mutex *)m); }
#endif

static struct sc_stream_ov_sqlite make_ov_sqlite(
    int (*exec_fn)(void *, const char *, int (*)(void *, int, char **, char **), void *, char **),
    int with_db_config) {
    struct sc_stream_ov_sqlite q;
    memset(&q, 0, sizeof q);
    q.exec = exec_fn;
    q.filename = ov_main;
    q.db_readonly = ov_ro;
#ifdef SC_STREAM_OV_SQLITE_DBCONFIG_ENABLE_TRIGGER
    if (with_db_config) {
        q.db_config = ov_db_config;
        q.db_mutex = ov_db_mutex;
        q.mutex_enter = ov_mutex_enter;
        q.mutex_leave = ov_mutex_leave;
    }
#else
    (void)with_db_config;
#endif
    return q;
}

static void put_be64(uchar *p, uint64_t v) {
    for (int i = 0; i < 8; i++) p[i] = (uchar)(v >> (56 - 8 * i));
}

static void put_le32(uchar *p, uint32_t v) {
    p[0] = (uchar)v;
    p[1] = (uchar)(v >> 8);
    p[2] = (uchar)(v >> 16);
    p[3] = (uchar)(v >> 24);
}

static void build_raw_overview(uchar raw[SC_STREAM_OV_RAW_LEN], uchar low, uchar mid, uchar high) {
    memset(raw, 0, SC_STREAM_OV_RAW_LEN);
    put_be64(raw, SC_STREAM_OV_BINS);
    put_be64(raw + 8, SC_STREAM_OV_BINS);
    double step = 4410.0;
    uint64_t step_bits = 0;
    memcpy(&step_bits, &step, 8);
    put_be64(raw + 16, step_bits);
    for (size_t i = 0; i < SC_STREAM_OV_BINS; i++) {
        raw[24 + i * 3 + 0] = low;
        raw[24 + i * 3 + 1] = mid;
        raw[24 + i * 3 + 2] = high;
    }
    raw[SC_STREAM_OV_RAW_LEN - 3] = low;
    raw[SC_STREAM_OV_RAW_LEN - 2] = mid;
    raw[SC_STREAM_OV_RAW_LEN - 1] = high;
}

typedef int (*compress2_fn)(unsigned char *, unsigned long *, const unsigned char *, unsigned long, int);
static size_t build_qcompress(const uchar *raw, size_t raw_len, uchar *out, size_t cap) {
    static compress2_fn fn;
    if (!fn) {
        fn = (compress2_fn)dlsym(RTLD_DEFAULT, "compress2");
        if (!fn) {
            void *h = dlopen("libz.so.1", RTLD_LAZY | RTLD_LOCAL);
            assert(h != NULL);
            fn = (compress2_fn)dlsym(h, "compress2");
        }
        assert(fn != NULL);
    }
    assert(cap > 4u);
    out[0] = (uchar)(raw_len >> 24);
    out[1] = (uchar)(raw_len >> 16);
    out[2] = (uchar)(raw_len >> 8);
    out[3] = (uchar)raw_len;
    unsigned long dst_len = (unsigned long)(cap - 4u);
    assert(fn(out + 4u, &dst_len, raw, (unsigned long)raw_len, 6) == 0);
    return 4u + (size_t)dst_len;
}

static void to_upper_hex(const uchar *src, size_t len, char *out, size_t cap) {
    static const char digits[] = "0123456789ABCDEF";
    assert(2u * len + 1u <= cap);
    for (size_t i = 0; i < len; i++) {
        out[2 * i] = digits[src[i] >> 4];
        out[2 * i + 1] = digits[src[i] & 15];
    }
    out[2 * len] = '\0';
}

static size_t build_sidecar(uchar *out, size_t cap, const uchar raw[SC_STREAM_OV_RAW_LEN], const uchar *z, size_t z_len) {
    size_t total = SC_STREAM_OV_HDR_LEN + SC_STREAM_OV_RAW_LEN + z_len;
    assert(total <= cap);
    memcpy(out, SC_STREAM_OV_MAGIC, 5);
    put_le32(out + 5, SC_STREAM_OV_RAW_LEN);
    put_le32(out + 9, (uint32_t)z_len);
    memcpy(out + SC_STREAM_OV_HDR_LEN, raw, SC_STREAM_OV_RAW_LEN);
    memcpy(out + SC_STREAM_OV_HDR_LEN + SC_STREAM_OV_RAW_LEN, z, z_len);
    uint32_t crc = sc_ov_crc32(out + SC_STREAM_OV_HDR_LEN, SC_STREAM_OV_RAW_LEN + z_len);
    put_le32(out + 13, crc);
    return total;
}

static int emit_calls;
static int emit_ov_calls;
static size_t emit_ov_bins_total;
static int emit_sig;
static size_t emit_len;
static uchar emit_buf[SC_STREAM_OV_RAW_LEN + 64];

static void fake_activate(void *sender, const void *meta, int sig, void **args) {
    (void)sender;
    (void)meta;
    emit_calls++;
    emit_sig = sig;
    if (args && args[1] && (sig == OA_OVERVIEW || sig == OA_OVERVIEW_RGB)) {
        const struct oa_bytes *b = args[1];
        emit_len = (size_t)b->size;
        if (emit_len <= sizeof emit_buf) memcpy(emit_buf, b->ptr, emit_len);
        if (sig == OA_OVERVIEW) {
            emit_ov_calls++;
            if (emit_len >= 27u) emit_ov_bins_total += (size_t)sc_ov_be64((const uchar *)b->ptr);
        }
    }
}

static void feed_chunked_overview(void *runner, const uchar stock_raw[SC_STREAM_OV_RAW_LEN], size_t chunks) {
    assert(SC_STREAM_OV_BINS % chunks == 0);
    size_t step_bins = SC_STREAM_OV_BINS / chunks;
    uchar chunk[SC_STREAM_OV_RAW_LEN];
    for (size_t c = 0; c < chunks; c++) {
        size_t len = 24u + step_bins * 3u + 3u;
        put_be64(chunk, step_bins);
        put_be64(chunk + 8, SC_STREAM_OV_BINS);
        memcpy(chunk + 16, stock_raw + 16, 8);
        memcpy(chunk + 24, stock_raw + 24 + c * step_bins * 3u, step_bins * 3u);
        memcpy(chunk + 24 + step_bins * 3u, stock_raw + SC_STREAM_OV_RAW_LEN - 3u, 3);
        struct oa_bytes qb = {NULL, (char *)chunk, (ssize_t)len};
        void *cargs[2] = {NULL, &qb};
        oa_activate_stream_ov(runner, oa_meta, OA_OVERVIEW, cargs);
    }
    double bpm = 155.0;
    void *dargs[2] = {NULL, &bpm};
    oa_activate_stream_ov(runner, oa_meta, OA_DONE, dargs);
}

static int fake_refs;
static uchar fake_alloc[SC_STREAM_OV_RAW_LEN + 64];
static void fake_make_bytes(struct oa_bytes *out, const char *data, ssize_t len) {
    assert(len >= 0 && (size_t)len <= sizeof fake_alloc);
    fake_refs = 2; // prevent free(&fake_refs) inside inline ~QByteArray
    memcpy(fake_alloc, data, (size_t)len);
    out->d = &fake_refs;
    out->ptr = (char *)fake_alloc;
    out->size = len;
}

static void touch_file(const char *path, const void *data, size_t len) {
    FILE *f = fopen(path, "wb");
    assert(f && fwrite(data, 1, len, f) == len && !fclose(f));
}

static size_t ascii_to_u16(const char *s, uint16_t *out, size_t cap) {
    size_t n = strlen(s);
    assert(n < cap);
    for (size_t i = 0; i < n; i++) out[i] = (unsigned char)s[i];
    out[n] = 0;
    return n;
}

static int file_count(const char *path, const char *needle) {
    FILE *f = fopen(path, "r");
    if (!f) return 0;
    char line[1024];
    int n = 0;
    while (fgets(line, sizeof line, f)) {
        if (strstr(line, needle)) n++;
    }
    fclose(f);
    return n;
}

static const uchar *oa_orig_raw;
static int oa_orig_mode; // 0=full, 1=partial(2/4), 2=stopped, 3=odd passthrough, 4=empty, 5=chunks-no-terminal
static void fake_oa_orig(void *o, const struct oa_string *path, const uchar *prefs, int overview_size) {
    (void)path;
    (void)prefs;
    (void)overview_size;
    if (oa_orig_mode == 3) {
        uchar odd[SC_STREAM_OV_RAW_LEN];
        memcpy(odd, oa_orig_raw, sizeof odd);
        put_be64(odd + 8, 512);
        struct oa_bytes qb = {NULL, (char *)odd, SC_STREAM_OV_RAW_LEN};
        void *args[2] = {NULL, &qb};
        oa_activate_stream_ov(o, oa_meta, OA_OVERVIEW, args);
        double bpm = 155.0;
        void *dargs[2] = {NULL, &bpm};
        oa_activate_stream_ov(o, oa_meta, OA_DONE, dargs);
        return;
    }
    if (oa_orig_mode == 4) {
        double bpm = 155.0;
        void *dargs[2] = {NULL, &bpm};
        oa_activate_stream_ov(o, oa_meta, OA_DONE, dargs);
        return;
    }
    size_t emit_chunks = (oa_orig_mode == 0) ? 4 : 2;
    size_t step_bins = SC_STREAM_OV_BINS / 4;
    uchar chunk[SC_STREAM_OV_RAW_LEN];
    for (size_t c = 0; c < emit_chunks; c++) {
        size_t len = 24u + step_bins * 3u + 3u;
        put_be64(chunk, step_bins);
        put_be64(chunk + 8, SC_STREAM_OV_BINS);
        memcpy(chunk + 16, oa_orig_raw + 16, 8);
        memcpy(chunk + 24, oa_orig_raw + 24 + c * step_bins * 3u, step_bins * 3u);
        memcpy(chunk + 24 + step_bins * 3u, oa_orig_raw + SC_STREAM_OV_RAW_LEN - 3u, 3);
        struct oa_bytes qb = {NULL, (char *)chunk, (ssize_t)len};
        void *cargs[2] = {NULL, &qb};
        oa_activate_stream_ov(o, oa_meta, OA_OVERVIEW, cargs);
    }
    if (oa_orig_mode == 5) {
        // Return without emitting OA_DONE, OA_STOPPED, or OA_FINISHED.
        return;
    }
    if (oa_orig_mode == 2) {
        __atomic_store_n((uchar *)o + OA_STOP, 1, __ATOMIC_RELEASE);
        oa_activate_stream_ov(o, oa_meta, OA_STOPPED, NULL);
        return;
    }
    double bpm = 155.0;
    void *dargs[2] = {NULL, &bpm};
    oa_activate_stream_ov(o, oa_meta, OA_DONE, dargs);
}

#if !defined(__aarch64__)
static const char *fake_stmt_sql_str;
static void *fake_stmt_db_ptr;
static int fake_rbx_bind_fn(void *stmt, int i, long long v) {
    (void)stmt;
    (void)i;
    (void)v;
    return 0;
}
static int fake_rbx_prepare_fn(void *db, const char *s, int n, unsigned f, void *o, void **st, const char **t) {
    (void)db;
    (void)s;
    (void)n;
    (void)f;
    (void)o;
    (void)st;
    (void)t;
    return 0;
}
static const char *fake_stmt_sql_fn(void *stmt) {
    (void)stmt;
    return fake_stmt_sql_str;
}
static void *fake_stmt_db_fn(void *stmt) {
    (void)stmt;
    return fake_stmt_db_ptr;
}
#endif

static void assert_perf_hex(sqlite3 *db, long long track_id, const char *expected) {
    sqlite3_stmt *st = NULL;
    char sql[256];
    snprintf(sql, sizeof sql,
             "SELECT hex(trackData)||'/'||hex(overviewWaveFormData)||'/'||hex(beatData)||'/'||hex(quickCues)||'/'||hex(loops) "
             "FROM main.PerformanceData WHERE trackId=%lld",
             track_id);
    assert(sqlite3_prepare_v2(db, sql, -1, &st, NULL) == SQLITE_OK);
    assert(sqlite3_step(st) == SQLITE_ROW);
    const char *got = (const char *)sqlite3_column_text(st, 0);
    if (!got || strcmp(got, expected) != 0) {
        fprintf(stderr, "FAIL assert_perf_hex track=%lld got=%s want=%s\n", track_id, got ? got : "(null)", expected);
        exit(1);
    }
    sqlite3_finalize(st);
}

static char *load_real_engine_schema(void) {
    const char *candidates[] = {
        getenv("ENGINEX_SCHEMA_SQL"),
        "pkg/enginedb/schema.sql",
        "../../pkg/enginedb/schema.sql",
    };
    FILE *f = NULL;
    for (size_t i = 0; i < sizeof candidates / sizeof *candidates; i++) {
        if (!candidates[i] || !*candidates[i]) continue;
        f = fopen(candidates[i], "rb");
        if (f) break;
    }
    if (!f) {
        fprintf(stderr, "FAIL: could not open pkg/enginedb/schema.sql\n");
        exit(1);
    }
    assert(!fseek(f, 0, SEEK_END));
    long sz = ftell(f);
    assert(sz > 0);
    rewind(f);
    char *buf = malloc((size_t)sz + 1u);
    assert(buf && fread(buf, 1, (size_t)sz, f) == (size_t)sz);
    buf[sz] = '\0';
    fclose(f);
    return buf;
}

static const char *race_mutation_sql;
static int race_mutation_fired;
static int race_exec_wrapper(void *db, const char *sql, int (*row)(void *, int, char **, char **), void *arg, char **err) {
    // Fire the simulated concurrent Engine mutation right before the UPDATE runs.
    if (race_mutation_sql && !race_mutation_fired && !strncmp(sql, "UPDATE ", 7)) {
        race_mutation_fired = 1;
        assert(sqlite3_exec(db, race_mutation_sql, NULL, NULL, NULL) == SQLITE_OK);
    }
    return sqlite3_exec(db, sql, row, arg, err);
}

static void run_bad_z_regression(const char *tmp, const char *ovdir, const char *dldir, const char *key,
                                 const char *fp, const uchar stock_raw[SC_STREAM_OV_RAW_LEN],
                                 const uchar peak_raw[SC_STREAM_OV_RAW_LEN]) {
    char sc_path[512], ready_path[256], db_path[256];
    snprintf(sc_path, sizeof sc_path, "%s/%s.ov", ovdir, fp);
    snprintf(ready_path, sizeof ready_path, "%s/.ready", ovdir);
    snprintf(db_path, sizeof db_path, "%s/badz.db", tmp);
    touch_file(ready_path, "", 0);

    sqlite3 *db = NULL;
    assert(sqlite3_open(db_path, &db) == SQLITE_OK);
    char sql[1024];
    snprintf(sql, sizeof sql,
             "CREATE TABLE Track (id INTEGER PRIMARY KEY, uri TEXT, label TEXT, path TEXT, isAnalyzed INTEGER);"
             "CREATE TABLE PerformanceData (trackId INTEGER PRIMARY KEY, trackData BLOB, overviewWaveFormData BLOB, beatData BLOB, quickCues BLOB, loops BLOB);"
             "INSERT INTO Track VALUES (1, 'streaming://TIDAL/Track/501', 'Deezer', '../../../data/downloads/TIDAL/%s.flac', 1);"
             "INSERT INTO PerformanceData VALUES (1, X'deadbeef', X'0102', X'cafe', X'babe', X'f00d');",
             key);
    assert(sqlite3_exec(db, sql, NULL, NULL, NULL) == SQLITE_OK);
    struct sc_stream_ov_sqlite q = make_ov_sqlite(ov_exec, 1);

    // 1. Valid CRC, qCompress prefix 3099, valid zlib header, but inflates to 0 bytes.
    static const uchar z_empty[] = {0x00, 0x00, 0x0c, 0x1b, 0x78, 0x9c, 0x03, 0x00, 0x00, 0x00, 0x00, 0x01};
    uchar sc[16384];
    size_t sc_len = build_sidecar(sc, sizeof sc, peak_raw, z_empty, sizeof z_empty);
    if (sc_stream_ov_parse(sc, sc_len, NULL, NULL, NULL)) {
        fprintf(stderr, "FAIL bad_z: sc_stream_ov_parse accepted valid-CRC 0-byte zlib payload\n");
        exit(1);
    }
    touch_file(sc_path, sc, sc_len);
    const char *r = sc_stream_ov_fill_track(&q, db, 1, NULL, 0);
    if (!r || strcmp(r, "stream-ov-db-bad") != 0) {
        fprintf(stderr, "FAIL bad_z: empty zlib returned %s want stream-ov-db-bad\n", r ? r : "(null)");
        exit(1);
    }
    assert_perf_hex(db, 1, "DEADBEEF/0102/CAFE/BABE/F00D");

    // 2. Valid CRC, inflates to 3099 bytes, but contents do NOT match the validated raw half.
    uchar z_wrong[8192];
    size_t z_wrong_len = build_qcompress(stock_raw, SC_STREAM_OV_RAW_LEN, z_wrong, sizeof z_wrong);
    sc_len = build_sidecar(sc, sizeof sc, peak_raw, z_wrong, z_wrong_len);
    if (sc_stream_ov_parse(sc, sc_len, NULL, NULL, NULL)) {
        fprintf(stderr, "FAIL bad_z: sc_stream_ov_parse accepted valid-CRC mismatched compressed payload\n");
        exit(1);
    }
    touch_file(sc_path, sc, sc_len);
    r = sc_stream_ov_fill_track(&q, db, 1, NULL, 0);
    if (!r || strcmp(r, "stream-ov-db-bad") != 0) {
        fprintf(stderr, "FAIL bad_z: mismatched zlib returned %s want stream-ov-db-bad\n", r ? r : "(null)");
        exit(1);
    }
    assert_perf_hex(db, 1, "DEADBEEF/0102/CAFE/BABE/F00D");

    // 3. Valid CRC, valid 3099-byte zlib stream matching raw, plus 1 trailing garbage byte.
    uchar z_trail[8192];
    size_t z_trail_len = build_qcompress(peak_raw, SC_STREAM_OV_RAW_LEN, z_trail, sizeof z_trail - 1u);
    z_trail[z_trail_len++] = 0x42;
    sc_len = build_sidecar(sc, sizeof sc, peak_raw, z_trail, z_trail_len);
    if (sc_stream_ov_parse(sc, sc_len, NULL, NULL, NULL)) {
        fprintf(stderr, "FAIL bad_z: sc_stream_ov_parse accepted trailing bytes after zlib stream\n");
        exit(1);
    }

    (void)dldir;
    sqlite3_close(db);
    puts("case bad_z: PASS");
}

static void run_real_schema_triggers_regression(const char *tmp, const char *ovdir, const char *key,
                                                const char *fp, const uchar peak_raw[SC_STREAM_OV_RAW_LEN],
                                                const uchar *valid_z, size_t valid_z_len, const char *valid_z_hex) {
    char sc_path[512], ready_path[256], db_path[256];
    snprintf(sc_path, sizeof sc_path, "%s/%s.ov", ovdir, fp);
    snprintf(ready_path, sizeof ready_path, "%s/.ready", ovdir);
    snprintf(db_path, sizeof db_path, "%s/real_schema_m.db", tmp);
    uchar sc[16384];
    size_t sc_len = build_sidecar(sc, sizeof sc, peak_raw, valid_z, valid_z_len);
    touch_file(sc_path, sc, sc_len);
    touch_file(ready_path, "", 0);

    sqlite3 *db = NULL;
    assert(sqlite3_open(db_path, &db) == SQLITE_OK);
    char *schema = load_real_engine_schema();
    char *errmsg = NULL;
    if (sqlite3_exec(db, schema, NULL, NULL, &errmsg) != SQLITE_OK) {
        fprintf(stderr, "FAIL real_schema_triggers: schema exec failed: %s\n", errmsg ? errmsg : "?");
        exit(1);
    }
    free(schema);
    assert(sqlite3_exec(db,
                        "INSERT INTO Information(uuid,schemaVersionMajor,schemaVersionMinor,schemaVersionPatch) "
                        "VALUES('test-library-uuid',3,0,2);",
                        NULL, NULL, NULL) == SQLITE_OK);

    // Insert two analyzed streaming tracks using the real Engine schema (triggers fire on INSERT).
    char ins[2048];
    snprintf(ins, sizeof ins,
             "INSERT INTO Track(id,uri,label,path,isAnalyzed,lastEditTime) "
             "VALUES(1,'streaming://TIDAL/Track/2001','Deezer','../../../data/downloads/TIDAL/%s.flac',1,1700000000);"
             "INSERT INTO Track(id,uri,label,path,isAnalyzed,originTrackId,originDatabaseUuid,lastEditTime) "
             "VALUES(2,'streaming://TIDAL/Track/2002','Deezer','../../../downloads/TIDAL/%s.flac',1,2,'orig-uuid',1700000000);"
             "UPDATE PerformanceData SET trackData=X'deadbeef',overviewWaveFormData=X'0102',beatData=X'cafe',quickCues=X'babe',loops=X'f00d' WHERE trackId IN (1,2);",
             key, key);
    assert(sqlite3_exec(db, ins, NULL, NULL, NULL) == SQLITE_OK);

    // Put track 1 into the exact stick state the review flagged: missing origin fields + fixed old lastEditTime,
    // and track 2 with explicit origin + fixed old lastEditTime, then re-enable triggers.
    assert(sqlite3_db_config(db, SQLITE_DBCONFIG_ENABLE_TRIGGER, 0, NULL) == SQLITE_OK);
    assert(sqlite3_exec(db,
                        "UPDATE Track SET lastEditTime=1700000000, originTrackId=NULL, originDatabaseUuid=NULL WHERE id=1;"
                        "UPDATE Track SET lastEditTime=1700000000, originTrackId=2, originDatabaseUuid='orig-uuid' WHERE id=2;",
                        NULL, NULL, NULL) == SQLITE_OK);
    assert(sqlite3_db_config(db, SQLITE_DBCONFIG_ENABLE_TRIGGER, 1, NULL) == SQLITE_OK);

    // Prepare an outer mid-step statement and Engine's bound PerformanceData statement to verify
    // SQLITE_DBCONFIG_ENABLE_TRIGGER toggling does not break active or bound prepare_v2 statements.
    sqlite3_stmt *outer = NULL, *perf_stmt = NULL;
    assert(sqlite3_prepare_v2(db, "SELECT id FROM Track ORDER BY id", -1, &outer, NULL) == SQLITE_OK);
    assert(sqlite3_step(outer) == SQLITE_ROW && sqlite3_column_int(outer, 0) == 1);
    assert(sqlite3_prepare_v2(db,
                              "SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, "
                              "thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = ?",
                              -1, &perf_stmt, NULL) == SQLITE_OK);
    assert(sqlite3_bind_int64(perf_stmt, 1, 1) == SQLITE_OK);

    struct sc_stream_ov_sqlite q = make_ov_sqlite(ov_exec, 1);
    fake_db_name_override = "/media/TESTSD/Engine Library/Database2/m.db";
    const char *r1 = sc_stream_ov_fill_track(&q, db, 1, NULL, 0);
    if (!r1 || strcmp(r1, "stream-ov-db-swap") != 0) {
        fprintf(stderr, "FAIL real_schema_triggers: track 1 got %s want stream-ov-db-swap\n", r1 ? r1 : "(null)");
        exit(1);
    }
    const char *r2 = sc_stream_ov_fill_track(&q, db, 2, NULL, 0);
    if (!r2 || strcmp(r2, "stream-ov-db-swap") != 0) {
        fprintf(stderr, "FAIL real_schema_triggers: track 2 got %s want stream-ov-db-swap\n", r2 ? r2 : "(null)");
        exit(1);
    }

    // Bound statement must step cleanly and return the upgraded overview blob.
    assert(sqlite3_step(perf_stmt) == SQLITE_ROW);
    assert((size_t)sqlite3_column_bytes(perf_stmt, 2) == valid_z_len);
    assert(!memcmp(sqlite3_column_blob(perf_stmt, 2), valid_z, valid_z_len));
    sqlite3_finalize(perf_stmt);
    assert(sqlite3_step(outer) == SQLITE_ROW && sqlite3_column_int(outer, 0) == 2);
    assert(sqlite3_step(outer) == SQLITE_DONE);
    sqlite3_finalize(outer);

    // PerformanceData must have changed ONLY overviewWaveFormData.
    char want_perf[16384];
    snprintf(want_perf, sizeof want_perf, "DEADBEEF/%s/CAFE/BABE/F00D", valid_z_hex);
    assert_perf_hex(db, 1, want_perf);
    assert_perf_hex(db, 2, want_perf);

    // Track rows MUST be completely unchanged: lastEditTime still 1700000000 and origin NOT repaired on track 1!
    sqlite3_stmt *chk = NULL;
    assert(sqlite3_prepare_v2(db, "SELECT lastEditTime, originTrackId IS NULL, originDatabaseUuid IS NULL FROM Track WHERE id=1", -1, &chk, NULL) == SQLITE_OK);
    assert(sqlite3_step(chk) == SQLITE_ROW);
    long long t1_edit = sqlite3_column_int64(chk, 0);
    int t1_oid_null = sqlite3_column_int(chk, 1);
    int t1_ouuid_null = sqlite3_column_int(chk, 2);
    sqlite3_finalize(chk);
    if (t1_edit != 1700000000LL || !t1_oid_null || !t1_ouuid_null) {
        fprintf(stderr, "FAIL real_schema_triggers: track 1 mutated by triggers: lastEditTime=%lld originIdNull=%d originUuidNull=%d\n",
                t1_edit, t1_oid_null, t1_ouuid_null);
        exit(1);
    }
    assert(sqlite3_prepare_v2(db, "SELECT lastEditTime, originTrackId, originDatabaseUuid FROM Track WHERE id=2", -1, &chk, NULL) == SQLITE_OK);
    assert(sqlite3_step(chk) == SQLITE_ROW);
    long long t2_edit = sqlite3_column_int64(chk, 0);
    long long t2_oid = sqlite3_column_int64(chk, 1);
    const char *t2_ouuid = (const char *)sqlite3_column_text(chk, 2);
    if (t2_edit != 1700000000LL || t2_oid != 2 || !t2_ouuid || strcmp(t2_ouuid, "orig-uuid") != 0) {
        fprintf(stderr, "FAIL real_schema_triggers: track 2 mutated: lastEditTime=%lld oid=%lld uuid=%s\n",
                t2_edit, t2_oid, t2_ouuid ? t2_ouuid : "(null)");
        exit(1);
    }
    sqlite3_finalize(chk);

    // Second call must report current without writing or firing triggers.
    const char *r1b = sc_stream_ov_fill_track(&q, db, 1, NULL, 0);
    assert(r1b && !strcmp(r1b, "stream-ov-db-current"));

    // Subsequent normal Engine UPDATE must still fire BOTH triggers (triggers were properly restored!).
    assert(sqlite3_exec(db, "UPDATE PerformanceData SET overviewWaveFormData=X'0909' WHERE trackId=1", NULL, NULL, NULL) == SQLITE_OK);
    assert(sqlite3_prepare_v2(db, "SELECT lastEditTime, originTrackId, originDatabaseUuid FROM Track WHERE id=1", -1, &chk, NULL) == SQLITE_OK);
    assert(sqlite3_step(chk) == SQLITE_ROW);
    long long t1_after = sqlite3_column_int64(chk, 0);
    long long t1_oid_after = sqlite3_column_int64(chk, 1);
    const char *t1_uuid_after = (const char *)sqlite3_column_text(chk, 2);
    if (t1_after == 1700000000LL || t1_oid_after != 1 || !t1_uuid_after || strcmp(t1_uuid_after, "test-library-uuid") != 0) {
        fprintf(stderr, "FAIL real_schema_triggers: triggers not restored after swap: edit=%lld oid=%lld uuid=%s\n",
                t1_after, t1_oid_after, t1_uuid_after ? t1_uuid_after : "(null)");
        exit(1);
    }
    sqlite3_finalize(chk);

#ifdef SC_STREAM_OV_SQLITE_DBCONFIG_ENABLE_TRIGGER
    // Without db_config wired, sc_stream_ov_fill_track MUST fail closed and never fire triggers.
    assert(sqlite3_db_config(db, SQLITE_DBCONFIG_ENABLE_TRIGGER, 0, NULL) == SQLITE_OK);
    assert(sqlite3_exec(db, "UPDATE PerformanceData SET overviewWaveFormData=X'0102' WHERE trackId=2;", NULL, NULL, NULL) == SQLITE_OK);
    assert(sqlite3_db_config(db, SQLITE_DBCONFIG_ENABLE_TRIGGER, 1, NULL) == SQLITE_OK);
    struct sc_stream_ov_sqlite q_no_cfg = make_ov_sqlite(ov_exec, 0);
    const char *r_nocfg = sc_stream_ov_fill_track(&q_no_cfg, db, 2, NULL, 0);
    if (!r_nocfg || strcmp(r_nocfg, "stream-ov-db-err") != 0) {
        fprintf(stderr, "FAIL real_schema_triggers: missing db_config returned %s want stream-ov-db-err\n",
                r_nocfg ? r_nocfg : "(null)");
        exit(1);
    }
    assert_perf_hex(db, 2, "DEADBEEF/0102/CAFE/BABE/F00D");
#endif

    fake_db_name_override = NULL;
    sqlite3_close(db);
    puts("case real_schema_triggers: PASS");
}

static void run_identity_race_regression(const char *tmp, const char *ovdir, const char *key,
                                         const char *fp, const uchar peak_raw[SC_STREAM_OV_RAW_LEN],
                                         const uchar *valid_z, size_t valid_z_len, const char *valid_z_hex) {
    char sc_path[512], ready_path[256], db_path[256], aux_path[256];
    snprintf(sc_path, sizeof sc_path, "%s/%s.ov", ovdir, fp);
    snprintf(ready_path, sizeof ready_path, "%s/.ready", ovdir);
    snprintf(db_path, sizeof db_path, "%s/race.db", tmp);
    snprintf(aux_path, sizeof aux_path, "%s/aux.db", tmp);
    uchar sc[16384];
    size_t sc_len = build_sidecar(sc, sizeof sc, peak_raw, valid_z, valid_z_len);
    touch_file(sc_path, sc, sc_len);
    touch_file(ready_path, "", 0);

    const char *mutations[3] = {
        "UPDATE main.Track SET uri = 'streaming://TIDAL/Track/999999' WHERE id = 1",
        "UPDATE main.Track SET label = 'rekordbox [128 BPM]' WHERE id = 1",
        "UPDATE main.Track SET path = '../Contents/RelinkedLocal.flac' WHERE id = 1",
    };
    const char *names[3] = {"uri-relink", "label-to-rekordbox", "path-to-local"};

    for (int m = 0; m < 3; m++) {
        unlink(db_path);
        sqlite3 *db = NULL;
        assert(sqlite3_open(db_path, &db) == SQLITE_OK);
        char setup[1024];
        snprintf(setup, sizeof setup,
                 "CREATE TABLE Track (id INTEGER PRIMARY KEY, uri TEXT, label TEXT, path TEXT, isAnalyzed INTEGER);"
                 "CREATE TABLE PerformanceData (trackId INTEGER PRIMARY KEY, trackData BLOB, overviewWaveFormData BLOB, beatData BLOB, quickCues BLOB, loops BLOB);"
                 "INSERT INTO Track VALUES (1, 'streaming://TIDAL/Track/777', 'Deezer', '../../../data/downloads/TIDAL/%s.flac', 1);"
                 "INSERT INTO PerformanceData VALUES (1, X'deadbeef', X'0102', X'cafe', X'babe', X'f00d');",
                 key);
        assert(sqlite3_exec(db, setup, NULL, NULL, NULL) == SQLITE_OK);

        race_mutation_sql = mutations[m];
        race_mutation_fired = 0;
        struct sc_stream_ov_sqlite q = make_ov_sqlite(race_exec_wrapper, 1);
        const char *res = sc_stream_ov_fill_track(&q, db, 1, NULL, 0);
        race_mutation_sql = NULL;
        if (!race_mutation_fired) {
            fprintf(stderr, "FAIL identity_race (%s): mutation hook did not fire\n", names[m]);
            exit(1);
        }
        if (res != NULL) {
            fprintf(stderr, "FAIL identity_race (%s): expected NULL after concurrent drift, got %s\n", names[m], res);
            exit(1);
        }
        assert_perf_hex(db, 1, "DEADBEEF/0102/CAFE/BABE/F00D");
        sqlite3_close(db);
    }

    // Schema qualification: main.Track/main.PerformanceData targeted even when an attached DB also has Track/PerformanceData.
    unlink(db_path);
    unlink(aux_path);
    sqlite3 *db = NULL;
    assert(sqlite3_open(db_path, &db) == SQLITE_OK);
    char setup[2048];
    assert(snprintf(setup, sizeof setup,
             "ATTACH '%s' AS aux;"
             "CREATE TABLE aux.Track (id INTEGER PRIMARY KEY, uri TEXT, label TEXT, path TEXT, isAnalyzed INTEGER);"
             "CREATE TABLE aux.PerformanceData (trackId INTEGER PRIMARY KEY, trackData BLOB, overviewWaveFormData BLOB, beatData BLOB, quickCues BLOB, loops BLOB);"
             "INSERT INTO aux.Track VALUES (1, 'streaming://TIDAL/Track/888', 'Deezer', '../../../data/downloads/TIDAL/%s.flac', 1);"
             "INSERT INTO aux.PerformanceData VALUES (1, X'deadbeef', X'0102', X'cafe', X'babe', X'f00d');"
             "CREATE TABLE main.Track (id INTEGER PRIMARY KEY, uri TEXT, label TEXT, path TEXT, isAnalyzed INTEGER);"
             "CREATE TABLE main.PerformanceData (trackId INTEGER PRIMARY KEY, trackData BLOB, overviewWaveFormData BLOB, beatData BLOB, quickCues BLOB, loops BLOB);"
             "INSERT INTO main.Track VALUES (1, 'streaming://TIDAL/Track/888', 'Deezer', '../../../data/downloads/TIDAL/%s.flac', 1);"
             "INSERT INTO main.PerformanceData VALUES (1, X'deadbeef', X'0102', X'cafe', X'babe', X'f00d');",
             aux_path, key, key) < (int)sizeof setup);
    assert(sqlite3_exec(db, setup, NULL, NULL, NULL) == SQLITE_OK);
    struct sc_stream_ov_sqlite q = make_ov_sqlite(ov_exec, 1);
    const char *rmain = sc_stream_ov_fill_track(&q, db, 1, NULL, 0);
    assert(rmain && !strcmp(rmain, "stream-ov-db-swap"));
    char want_perf[16384];
    snprintf(want_perf, sizeof want_perf, "DEADBEEF/%s/CAFE/BABE/F00D", valid_z_hex);
    assert_perf_hex(db, 1, want_perf);
    sqlite3_stmt *st = NULL;
    assert(sqlite3_prepare_v2(db, "SELECT hex(overviewWaveFormData) FROM aux.PerformanceData WHERE trackId=1", -1, &st, NULL) == SQLITE_OK);
    assert(sqlite3_step(st) == SQLITE_ROW && !strcmp((const char *)sqlite3_column_text(st, 0), "0102"));
    sqlite3_finalize(st);
    sqlite3_close(db);
    puts("case identity_race: PASS");
}

static void run_no_terminal_signal_regression(const char *audio, const uchar stock_raw[SC_STREAM_OV_RAW_LEN]) {
    int dummy_meta = 0;
    _Alignas(8) uchar fake_runner[256] = {0};
    oa_meta = &dummy_meta;
    oa_activate = fake_activate;
    oa_make_bytes = fake_make_bytes;
    oa_orig = fake_oa_orig;
    oa_orig_raw = stock_raw;
    oa_stream_ov_slot = (uintptr_t *)&oa_activate;

    uint16_t u16_audio[256];
    struct oa_string s_audio = {NULL, u16_audio, (ssize_t)ascii_to_u16(audio, u16_audio, 256)};
    uchar prefs_main[32] = {0};

    emit_calls = 0;
    emit_ov_calls = 0;
    emit_ov_bins_total = 0;
    emit_sig = -1;
    emit_len = 0;
    memset(emit_buf, 0, sizeof emit_buf);
    oa_orig_mode = 5; // emits 2 chunks (256 bins each = 512 bins) and returns without DONE/STOPPED/FINISHED
    oa_process(fake_runner, &s_audio, prefs_main, SC_STREAM_OV_BINS);

    size_t step_bins = SC_STREAM_OV_BINS / 4u;
    size_t chunk_len = 24u + step_bins * 3u + 3u;
    if (emit_calls != 2 || emit_ov_calls != 2 || emit_ov_bins_total != SC_STREAM_OV_BINS / 2u ||
        emit_sig != OA_OVERVIEW || emit_len != chunk_len) {
        fprintf(stderr,
                "FAIL no_terminal_signal: progressive chunks not delivered (calls=%d ov_calls=%d bins=%zu sig=%d len=%zu want=%zu)\n",
                emit_calls, emit_ov_calls, emit_ov_bins_total, emit_sig, emit_len, chunk_len);
        exit(1);
    }
    assert(sc_ov_be64(emit_buf) == step_bins && sc_ov_be64(emit_buf + 8) == SC_STREAM_OV_BINS);
    assert(!memcmp(emit_buf + 24, stock_raw + 24 + step_bins * 3u, step_bins * 3u));
    assert(!memcmp(emit_buf + chunk_len - 3u, stock_raw + SC_STREAM_OV_RAW_LEN - 3u, 3u));
    assert(oa_stream_ov_ctx.active == 0);
    puts("case no_terminal_signal: PASS");
}

static void run_progressive_pass_through_regression(const char *ovdir, const char *audio, const char *fp,
                                                    const uchar stock_raw[SC_STREAM_OV_RAW_LEN],
                                                    const uchar peak_raw[SC_STREAM_OV_RAW_LEN],
                                                    const uchar *valid_z, size_t valid_z_len, const char *logpath) {
    char sc_path[512], ready_path[256];
    snprintf(sc_path, sizeof sc_path, "%s/%s.ov", ovdir, fp);
    snprintf(ready_path, sizeof ready_path, "%s/.ready", ovdir);

    int dummy_meta = 0;
    _Alignas(8) uchar fake_runner[256] = {0};
    oa_meta = &dummy_meta;
    oa_activate = fake_activate;
    oa_make_bytes = fake_make_bytes;

    // 1. Without a sidecar (first-load waitEngineIdle case): every stock chunk MUST pass through
    //    live during analysis BEFORE OA_DONE (no black screen while calculating).
    unlink(sc_path);
    unlink(logpath);
    oa_stream_ov_ctx.active = 1;
    oa_stream_ov_ctx.passthrough = 0;
    oa_stream_ov_ctx.finalized = 0;
    oa_stream_ov_ctx.bins = 0;
    oa_stream_ov_ctx.obj = fake_runner;
    snprintf(oa_stream_ov_ctx.path, sizeof oa_stream_ov_ctx.path, "%s", audio);
    emit_calls = 0;
    emit_ov_calls = 0;
    emit_ov_bins_total = 0;

    size_t chunks = 4u, step_bins = SC_STREAM_OV_BINS / chunks;
    size_t chunk_len = 24u + step_bins * 3u + 3u;
    uchar chunk[SC_STREAM_OV_RAW_LEN];
    for (size_t c = 0; c < chunks; c++) {
        put_be64(chunk, step_bins);
        put_be64(chunk + 8, SC_STREAM_OV_BINS);
        memcpy(chunk + 16, stock_raw + 16, 8);
        memcpy(chunk + 24, stock_raw + 24 + c * step_bins * 3u, step_bins * 3u);
        memcpy(chunk + 24 + step_bins * 3u, stock_raw + SC_STREAM_OV_RAW_LEN - 3u, 3);
        struct oa_bytes qb = {NULL, (char *)chunk, (ssize_t)chunk_len};
        void *cargs[2] = {NULL, &qb};
        oa_activate_stream_ov(fake_runner, oa_meta, OA_OVERVIEW, cargs);
        if (emit_ov_calls != (int)(c + 1) || emit_ov_bins_total != (c + 1) * step_bins ||
            emit_sig != OA_OVERVIEW || emit_len != chunk_len) {
            fprintf(stderr,
                    "FAIL progressive_pass_through (miss chunk %zu): buffered instead of passing through "
                    "(emit_ov_calls=%d bins=%zu len=%zu)\n",
                    c, emit_ov_calls, emit_ov_bins_total, emit_len);
            exit(1);
        }
    }
    double bpm = 128.0;
    void *dargs[2] = {NULL, &bpm};
    oa_activate_stream_ov(fake_runner, oa_meta, OA_DONE, dargs);
    assert(emit_ov_calls == 4 && emit_calls == 5 && emit_sig == OA_DONE);
    assert(file_count(logpath, "stream-ov-miss ") == 1);

    // 2. With a valid sidecar already present: stock chunks STILL pass through live during analysis,
    //    and OA_DONE emits ONE full 3099-byte peak replacement right before OA_DONE.
    uchar sc[16384];
    size_t sc_len = build_sidecar(sc, sizeof sc, peak_raw, valid_z, valid_z_len);
    touch_file(sc_path, sc, sc_len);
    touch_file(ready_path, "", 0);
    unlink(logpath);
    oa_stream_ov_ctx.passthrough = 0;
    oa_stream_ov_ctx.finalized = 0;
    oa_stream_ov_ctx.bins = 0;
    emit_calls = 0;
    emit_ov_calls = 0;
    emit_ov_bins_total = 0;
    memset(emit_buf, 0, sizeof emit_buf);
    for (size_t c = 0; c < chunks; c++) {
        put_be64(chunk, step_bins);
        put_be64(chunk + 8, SC_STREAM_OV_BINS);
        memcpy(chunk + 16, stock_raw + 16, 8);
        memcpy(chunk + 24, stock_raw + 24 + c * step_bins * 3u, step_bins * 3u);
        memcpy(chunk + 24 + step_bins * 3u, stock_raw + SC_STREAM_OV_RAW_LEN - 3u, 3);
        struct oa_bytes qb = {NULL, (char *)chunk, (ssize_t)chunk_len};
        void *cargs[2] = {NULL, &qb};
        oa_activate_stream_ov(fake_runner, oa_meta, OA_OVERVIEW, cargs);
        if (emit_ov_calls != (int)(c + 1) || emit_ov_bins_total != (c + 1) * step_bins) {
            fprintf(stderr, "FAIL progressive_pass_through (swap chunk %zu): emit_ov_calls=%d\n", c, emit_ov_calls);
            exit(1);
        }
    }
    oa_activate_stream_ov(fake_runner, oa_meta, OA_DONE, dargs);
    if (emit_ov_calls != 5 || emit_calls != 6 || emit_sig != OA_DONE ||
        emit_len != SC_STREAM_OV_RAW_LEN || memcmp(emit_buf, peak_raw, SC_STREAM_OV_RAW_LEN) != 0) {
        fprintf(stderr, "FAIL progressive_pass_through (swap end): ov_calls=%d calls=%d sig=%d len=%zu\n",
                emit_ov_calls, emit_calls, emit_sig, emit_len);
        exit(1);
    }
    assert(file_count(logpath, "stream-ov-swap ") == 1);
    oa_stream_ov_ctx.active = 0;
    puts("case progressive_pass_through: PASS");
}

static void run_symlink_dl_regression(const char *tmp, const char *ovdir, const char *key,
                                      const uchar stock_raw[SC_STREAM_OV_RAW_LEN],
                                      const uchar peak_raw[SC_STREAM_OV_RAW_LEN],
                                      const uchar *valid_z, size_t valid_z_len, const char *logpath) {
    char real_dl[256], link_dl[256], link_dl_slash[260], real_audio[320], link_audio[320];
    char outside_audio[256], escape_link[320], sc_path[512], ready_path[256];
    assert(snprintf(real_dl, sizeof real_dl, "%s/real_dl", tmp) < (int)sizeof real_dl);
    assert(snprintf(link_dl, sizeof link_dl, "%s/link_dl", tmp) < (int)sizeof link_dl);
    assert(snprintf(link_dl_slash, sizeof link_dl_slash, "%s/", link_dl) < (int)sizeof link_dl_slash);
    assert(!mkdir(real_dl, 0755));
    assert(!symlink(real_dl, link_dl));

    assert(snprintf(real_audio, sizeof real_audio, "%s/%s.flac", real_dl, key) < (int)sizeof real_audio);
    assert(snprintf(link_audio, sizeof link_audio, "%s%s.flac", link_dl_slash, key) < (int)sizeof link_audio);
    uchar payload[128] = "fLaC-symlink-dl-payload";
    touch_file(real_audio, payload, sizeof payload);

    char fp[65];
    assert(sc_stream_ov_fingerprint(real_audio, fp));
    snprintf(sc_path, sizeof sc_path, "%s/%s.ov", ovdir, fp);
    snprintf(ready_path, sizeof ready_path, "%s/.ready", ovdir);
    uchar sc[16384];
    size_t sc_len = build_sidecar(sc, sizeof sc, peak_raw, valid_z, valid_z_len);
    touch_file(sc_path, sc, sc_len);
    touch_file(ready_path, "", 0);

    const char *saved_dl = sc_stream_ov_downloads;
    sc_stream_ov_downloads = link_dl_slash;

    int dummy_meta = 0;
    _Alignas(8) uchar fake_runner[256] = {0};
    oa_meta = &dummy_meta;
    oa_activate = fake_activate;
    oa_make_bytes = fake_make_bytes;
    oa_orig = fake_oa_orig;
    oa_orig_raw = stock_raw;
    oa_stream_ov_slot = (uintptr_t *)&oa_activate;
    oa_orig_mode = 0;

    unlink(logpath);
    uint16_t u16_link[320];
    struct oa_string s_link = {NULL, u16_link, (ssize_t)ascii_to_u16(link_audio, u16_link, 320)};
    uchar prefs_main[32] = {0};
    emit_calls = 0;
    emit_ov_calls = 0;
    emit_ov_bins_total = 0;
    emit_len = 0;
    memset(emit_buf, 0, sizeof emit_buf);
    oa_process(fake_runner, &s_link, prefs_main, SC_STREAM_OV_BINS);

    if (emit_calls != 6 || emit_ov_calls != 5 || emit_len != SC_STREAM_OV_RAW_LEN ||
        memcmp(emit_buf, peak_raw, SC_STREAM_OV_RAW_LEN) != 0) {
        fprintf(stderr, "FAIL symlink_dl: analysis-end swap rejected symlinked download dir (emit_calls=%d ov_calls=%d swaps=%d misses=%d)\n",
                emit_calls, emit_ov_calls, file_count(logpath, "stream-ov-swap "), file_count(logpath, "stream-ov-miss "));
        sc_stream_ov_downloads = saved_dl;
        exit(1);
    }
    assert(file_count(logpath, "stream-ov-swap ") == 1);

    // Escape symlink inside real_dl pointing outside must still be rejected by both arming and loader.
    const char *esc_key = "fedcba9876543210fedcba9876543210fedcba98";
    assert(snprintf(outside_audio, sizeof outside_audio, "%s/outside.flac", tmp) < (int)sizeof outside_audio);
    assert(snprintf(escape_link, sizeof escape_link, "%s/%s.flac", real_dl, esc_key) < (int)sizeof escape_link);
    touch_file(outside_audio, payload, sizeof payload);
    assert(!symlink(outside_audio, escape_link));
    int status = SC_STREAM_OV_STATUS_OK;
    assert(sc_stream_ov_load(escape_link, NULL, NULL, NULL, &status) == NULL);

    sc_stream_ov_downloads = saved_dl;
    puts("case symlink_dl: PASS");
}

int main(int argc, char **argv) {
    const char *only = NULL;
    if (argc == 2 && !strncmp(argv[1], "--case=", 7)) only = argv[1] + 7;

    char tmp[] = "/tmp/stream-ov-test-XXXXXX";
    assert(mkdtemp(tmp));
    char ovdir[128], dldir[128], reldir[32], logpath[128];
    assert(snprintf(ovdir, sizeof ovdir, "%s/ov", tmp) < (int)sizeof ovdir);
    assert(snprintf(dldir, sizeof dldir, "%s/dl/", tmp) < (int)sizeof dldir);
    assert(snprintf(logpath, sizeof logpath, "%s/oa.log", tmp) < (int)sizeof logpath);
    snprintf(reldir, sizeof reldir, "rel/");
    assert(!mkdir(ovdir, 0755));
    assert(!mkdir(dldir, 0755));

    sc_stream_ov_dir = ovdir;
    sc_stream_ov_downloads = dldir;
    sc_stream_ov_downloads_rel = reldir;
    oa_log_path = logpath;

    const char *key = "0123456789abcdef0123456789abcdef01234567";
    char audio[256];
    snprintf(audio, sizeof audio, "%s%s.flac", dldir, key);
    uchar fake_audio[128] = "fLaC-test-payload";
    touch_file(audio, fake_audio, sizeof fake_audio);

    char fp[65];
    assert(sc_stream_ov_fingerprint(audio, fp));

    uchar stock_raw[SC_STREAM_OV_RAW_LEN], peak_raw[SC_STREAM_OV_RAW_LEN];
    build_raw_overview(stock_raw, 10, 12, 8);
    build_raw_overview(peak_raw, 90, 110, 45);
    uchar valid_z[8192];
    size_t valid_z_len = build_qcompress(peak_raw, SC_STREAM_OV_RAW_LEN, valid_z, sizeof valid_z);
    char valid_z_hex[16384];
    to_upper_hex(valid_z, valid_z_len, valid_z_hex, sizeof valid_z_hex);
    char want_perf[16500];
    snprintf(want_perf, sizeof want_perf, "DEADBEEF/%s/CAFE/BABE/F00D", valid_z_hex);

    if (only) {
        if (!strcmp(only, "bad_z")) {
            run_bad_z_regression(tmp, ovdir, dldir, key, fp, stock_raw, peak_raw);
        } else if (!strcmp(only, "real_schema_triggers")) {
            run_real_schema_triggers_regression(tmp, ovdir, key, fp, peak_raw, valid_z, valid_z_len, valid_z_hex);
        } else if (!strcmp(only, "identity_race")) {
            run_identity_race_regression(tmp, ovdir, key, fp, peak_raw, valid_z, valid_z_len, valid_z_hex);
        } else if (!strcmp(only, "no_terminal_signal")) {
            run_no_terminal_signal_regression(audio, stock_raw);
        } else if (!strcmp(only, "symlink_dl")) {
            run_symlink_dl_regression(tmp, ovdir, key, stock_raw, peak_raw, valid_z, valid_z_len, logpath);
        } else if (!strcmp(only, "progressive_pass_through")) {
            run_progressive_pass_through_regression(ovdir, audio, fp, stock_raw, peak_raw, valid_z, valid_z_len, logpath);
        } else {
            fprintf(stderr, "unknown case: %s\n", only);
            return 2;
        }
        return 0;
    }

    // Download path matching 40-hex key
    assert(sc_stream_ov_download_key(audio, dldir) != NULL);
    char am_mp4[256];
    snprintf(am_mp4, sizeof am_mp4, "%s%s.mp4", dldir, key);
    assert(sc_stream_ov_download_key(am_mp4, dldir) == NULL);
    assert(sc_stream_ov_download_key("/media/usb/song.flac", dldir) == NULL);

    uchar sc[16384];
    size_t sc_len = build_sidecar(sc, sizeof sc, peak_raw, valid_z, valid_z_len);

    // Sidecar validation cases
    const unsigned char *p_raw = NULL, *p_z = NULL;
    size_t p_zlen = 0;
    assert(sc_stream_ov_parse(sc, sc_len, &p_raw, &p_z, &p_zlen));
    sc[25] ^= 1;
    assert(!sc_stream_ov_parse(sc, sc_len, &p_raw, &p_z, &p_zlen));
    sc[25] ^= 1;
    assert(!sc_stream_ov_parse(sc, sc_len - 1, &p_raw, &p_z, &p_zlen));

    // Setup OfflineAnalyzer hook simulation
    int dummy_meta = 0;
    _Alignas(8) uchar fake_runner[256] = {0};
    oa_meta = &dummy_meta;
    oa_activate = fake_activate;
    oa_make_bytes = fake_make_bytes;
    struct oa_bytes stock_qb = {NULL, (char *)stock_raw, SC_STREAM_OV_RAW_LEN};
    void *args[2] = {NULL, &stock_qb};

    // 1. Missing sidecar -> progressive stock chunks pass through immediately; OA_DONE does not re-emit
    oa_stream_ov_ctx.active = 1;
    oa_stream_ov_ctx.passthrough = 0;
    oa_stream_ov_ctx.finalized = 0;
    oa_stream_ov_ctx.bins = 0;
    oa_stream_ov_ctx.obj = fake_runner;
    snprintf(oa_stream_ov_ctx.path, sizeof oa_stream_ov_ctx.path, "%s", audio);
    emit_calls = 0;
    emit_ov_calls = 0;
    emit_ov_bins_total = 0;
    feed_chunked_overview(fake_runner, stock_raw, 4);
    assert(emit_calls == 5 && emit_ov_calls == 4 && emit_ov_bins_total == SC_STREAM_OV_BINS &&
           emit_sig == OA_DONE && emit_len == 24u + (SC_STREAM_OV_BINS / 4u) * 3u + 3u);

    // 2. Broken sidecar -> fail open: progressive stock chunks pass through, no broken swap emitted
    char sc_path[512], ready_path[256];
    snprintf(sc_path, sizeof sc_path, "%s/%s.ov", ovdir, fp);
    snprintf(ready_path, sizeof ready_path, "%s/.ready", ovdir);
    sc[30] ^= 0xff;
    touch_file(sc_path, sc, sc_len);
    sc[30] ^= 0xff;
    oa_stream_ov_ctx.passthrough = 0;
    oa_stream_ov_ctx.finalized = 0;
    oa_stream_ov_ctx.bins = 0;
    emit_calls = 0;
    emit_ov_calls = 0;
    emit_ov_bins_total = 0;
    feed_chunked_overview(fake_runner, stock_raw, 4);
    assert(emit_calls == 5 && emit_ov_calls == 4 && emit_ov_bins_total == SC_STREAM_OV_BINS &&
           emit_sig == OA_DONE);

    // 3. Valid sidecar -> progressive stock chunks pass through AND OA_DONE emits full 3099-byte peak replacement;
    //    OA_OVERVIEW_RGB and unexpected formats remain untouched
    touch_file(sc_path, sc, sc_len);
    touch_file(ready_path, "", 0);
    oa_stream_ov_ctx.passthrough = 0;
    oa_stream_ov_ctx.finalized = 0;
    oa_stream_ov_ctx.bins = 0;
    emit_calls = 0;
    emit_ov_calls = 0;
    emit_ov_bins_total = 0;
    feed_chunked_overview(fake_runner, stock_raw, 4);
    assert(emit_calls == 6 && emit_ov_calls == 5 && emit_sig == OA_DONE &&
           emit_len == SC_STREAM_OV_RAW_LEN && !memcmp(emit_buf, peak_raw, SC_STREAM_OV_RAW_LEN));

    emit_calls = 0;
    oa_activate_stream_ov(fake_runner, oa_meta, OA_OVERVIEW_RGB, args);
    assert(emit_calls == 1 && !memcmp(emit_buf, stock_raw, SC_STREAM_OV_RAW_LEN));

    uchar odd_raw[SC_STREAM_OV_RAW_LEN];
    memcpy(odd_raw, stock_raw, sizeof odd_raw);
    put_be64(odd_raw + 8, 512);
    struct oa_bytes odd_qb = {NULL, (char *)odd_raw, SC_STREAM_OV_RAW_LEN};
    void *odd_args[2] = {NULL, &odd_qb};
    oa_stream_ov_ctx.passthrough = 0;
    oa_stream_ov_ctx.finalized = 0;
    oa_stream_ov_ctx.bins = 0;
    emit_calls = 0;
    oa_activate_stream_ov(fake_runner, oa_meta, OA_OVERVIEW, odd_args);
    assert(emit_calls == 1 && !memcmp(emit_buf, odd_raw, SC_STREAM_OV_RAW_LEN));
    oa_stream_ov_ctx.active = 0;

    // 4. Engine next-load SQLite fallback: updates ONLY overviewWaveFormData on analyzed streaming row
    char db_path[128];
    snprintf(db_path, sizeof db_path, "%s/stm.db", tmp);
    sqlite3 *db = NULL;
    assert(sqlite3_open(db_path, &db) == SQLITE_OK);
    char rel_dl[128];
    assert(snprintf(rel_dl, sizeof rel_dl, "%s%s.flac", reldir, key) < (int)sizeof rel_dl);
    assert(sqlite3_exec(db,
                        "CREATE TABLE Track (id INTEGER PRIMARY KEY, uri TEXT, label TEXT, path TEXT, isAnalyzed INTEGER);"
                        "CREATE TABLE PerformanceData (trackId INTEGER PRIMARY KEY, trackData BLOB, overviewWaveFormData BLOB, beatData BLOB, quickCues BLOB, loops BLOB);"
                        "INSERT INTO Track VALUES (1, 'streaming://TIDAL/Track/99', '', '', 1);"
                        "INSERT INTO Track VALUES (2, 'streaming://TIDAL/Track/100', 'rekordbox [128 BPM]', '', 1);"
                        "INSERT INTO Track VALUES (3, 'streaming://TIDAL/Track/101', '', '', 0);",
                        NULL, NULL, NULL) == SQLITE_OK);
    char upd_paths[512];
    snprintf(upd_paths, sizeof upd_paths,
             "UPDATE Track SET path = '%s' WHERE id IN (1,2,3);"
             "INSERT INTO PerformanceData VALUES (1, X'deadbeef', X'0102', X'cafe', X'babe', X'f00d');"
             "INSERT INTO PerformanceData VALUES (2, X'deadbeef', X'0102', X'cafe', X'babe', X'f00d');"
             "INSERT INTO PerformanceData VALUES (3, NULL, NULL, NULL, NULL, NULL);",
             rel_dl);
    assert(sqlite3_exec(db, upd_paths, NULL, NULL, NULL) == SQLITE_OK);

    struct sc_stream_ov_sqlite q = make_ov_sqlite(ov_exec, 1);
    char audio_out[PATH_MAX]; // the hook passes PATH_MAX too (stream_ov_fill)
    const char *r1 = sc_stream_ov_fill_track(&q, db, 1, audio_out, sizeof audio_out);
    assert(r1 && !strcmp(r1, "stream-ov-db-swap") && !strcmp(audio_out, audio));
    const char *r1b = sc_stream_ov_fill_track(&q, db, 1, audio_out, sizeof audio_out);
    assert(r1b && !strcmp(r1b, "stream-ov-db-current"));
    assert(!sc_stream_ov_fill_track(&q, db, 2, NULL, 0)); // rekordbox label ignored
    assert(!sc_stream_ov_fill_track(&q, db, 3, NULL, 0)); // unanalyzed trackData NULL ignored
    assert_perf_hex(db, 1, want_perf);
    sqlite3_close(db);

    // 5. Stage 3 regressions: drive m.db / stream-save relative paths, rbx_bind dispatch,
    //    local SD non-interference, and complete oa.log outcome logging + dedup.
    char mdb_path[128];
    snprintf(mdb_path, sizeof mdb_path, "%s/m.db", tmp);
    sqlite3 *mdb = NULL;
    assert(sqlite3_open(mdb_path, &mdb) == SQLITE_OK);
    assert(sqlite3_exec(mdb,
                        "CREATE TABLE Track (id INTEGER PRIMARY KEY, uri TEXT, label TEXT, path TEXT, isAnalyzed INTEGER);"
                        "CREATE TABLE PerformanceData (trackId INTEGER PRIMARY KEY, trackData BLOB, overviewWaveFormData BLOB, beatData BLOB, quickCues BLOB, loops BLOB);",
                        NULL, NULL, NULL) == SQLITE_OK);
    char drive_sql[2048];
    snprintf(drive_sql, sizeof drive_sql,
             "INSERT INTO Track VALUES (10, NULL, '', '../Contents/Artist/Track.flac', 1);"
             "INSERT INTO Track VALUES (11, 'streaming://TIDAL/Track/1796', 'Deezer', '../../../data/downloads/TIDAL/%s.flac', 1);"
             "INSERT INTO Track VALUES (12, 'streaming://TIDAL/Track/1797', 'Deezer', '../../../downloads/TIDAL/%s.flac', 1);"
             "INSERT INTO Track VALUES (13, 'streaming://TIDAL/Track/1798', 'Deezer', '../../../data/downloads/TIDAL/%s.temp', 1);"
             "INSERT INTO Track VALUES (14, 'streaming://TIDAL/Track/1799', 'Deezer', '../../../data/downloads/TIDAL/%s.mp4', 1);"
             "INSERT INTO PerformanceData VALUES (10, X'deadbeef', X'0102', X'cafe', X'babe', X'f00d');"
             "INSERT INTO PerformanceData VALUES (11, X'deadbeef', X'0102', X'cafe', X'babe', X'f00d');"
             "INSERT INTO PerformanceData VALUES (12, X'deadbeef', X'0102', X'cafe', X'babe', X'f00d');"
             "INSERT INTO PerformanceData VALUES (13, X'deadbeef', X'0102', X'cafe', X'babe', X'f00d');"
             "INSERT INTO PerformanceData VALUES (14, X'deadbeef', X'0102', X'cafe', X'babe', X'f00d');",
             key, key, key, key);
    assert(sqlite3_exec(mdb, drive_sql, NULL, NULL, NULL) == SQLITE_OK);

    // 5a. Selected SD/USB drive (/media/TESTSD/.../m.db) with ../../../data/downloads/TIDAL/
    fake_db_name_override = "/media/TESTSD/Engine Library/Database2/m.db";
    assert(!sc_stream_ov_fill_track(&q, mdb, 10, NULL, 0)); // local SD track untouched
    assert_perf_hex(mdb, 10, "DEADBEEF/0102/CAFE/BABE/F00D");
    const char *r11 = sc_stream_ov_fill_track(&q, mdb, 11, audio_out, sizeof audio_out);
    assert(r11 && !strcmp(r11, "stream-ov-db-swap") && !strcmp(audio_out, audio));
    assert_perf_hex(mdb, 11, want_perf);
    const char *r11b = sc_stream_ov_fill_track(&q, mdb, 11, NULL, 0);
    assert(r11b && !strcmp(r11b, "stream-ov-db-current"));
    assert(!sc_stream_ov_fill_track(&q, mdb, 13, NULL, 0)); // .temp still downloading
    const char *r14 = sc_stream_ov_fill_track(&q, mdb, 14, NULL, 0);
    assert(r14 && !strcmp(r14, "stream-ov-db-skip-ext")); // .mp4 unsupported container
    assert_perf_hex(mdb, 14, "DEADBEEF/0102/CAFE/BABE/F00D");

    // 5b. Internal stream-save drive (/data/enginex/stream-save/.../m.db) with ../../../downloads/TIDAL/
    fake_db_name_override = "/data/enginex/stream-save/Engine Library/Database2/m.db";
    const char *r12 = sc_stream_ov_fill_track(&q, mdb, 12, audio_out, sizeof audio_out);
    assert(r12 && !strcmp(r12, "stream-ov-db-swap"));
    assert_perf_hex(mdb, 12, want_perf);

    // 5c. Remote Link net:// ignored, read-only DB skipped
    assert(sqlite3_exec(mdb, "UPDATE PerformanceData SET overviewWaveFormData = X'0102' WHERE trackId = 12", NULL, NULL, NULL) == SQLITE_OK);
    fake_db_name_override = "net://1234/m.db";
    assert(!sc_stream_ov_fill_track(&q, mdb, 12, NULL, 0));
    fake_db_name_override = "/media/TESTSD/Engine Library/Database2/m.db";
    fake_db_ro_override = 1;
    const char *r12ro = sc_stream_ov_fill_track(&q, mdb, 12, NULL, 0);
    assert(r12ro && !strcmp(r12ro, "stream-ov-db-ro"));
    assert_perf_hex(mdb, 12, "DEADBEEF/0102/CAFE/BABE/F00D");
    fake_db_ro_override = 0;

    // 5d. Evicted/waiting audio, corrupt sidecar, missing sidecar status tags
    assert(sqlite3_exec(mdb, "UPDATE PerformanceData SET overviewWaveFormData = X'0102' WHERE trackId = 11", NULL, NULL, NULL) == SQLITE_OK);
    char audio_tmp[264];
    assert(snprintf(audio_tmp, sizeof audio_tmp, "%s.off", audio) < (int)sizeof audio_tmp);
    assert(!rename(audio, audio_tmp));
    const char *rwait = sc_stream_ov_fill_track(&q, mdb, 11, NULL, 0);
    assert(rwait && !strcmp(rwait, "stream-ov-db-wait"));
    assert(!rename(audio_tmp, audio));

    sc[30] ^= 0xff;
    touch_file(sc_path, sc, sc_len);
    sc[30] ^= 0xff;
    const char *rbad = sc_stream_ov_fill_track(&q, mdb, 11, NULL, 0);
    assert(rbad && !strcmp(rbad, "stream-ov-db-bad"));

    unlink(sc_path);
    const char *rmiss = sc_stream_ov_fill_track(&q, mdb, 11, NULL, 0);
    assert(rmiss && !strcmp(rmiss, "stream-ov-db-miss"));
    touch_file(sc_path, sc, sc_len);

#if !defined(__aarch64__)
    // 5e. Exact Stage 3 deck regression: rbx_bind with sc_rbs_enabled=1 and /media/TESTSD drive
    //     must still invoke stream_ov_fill on PerformanceData reads and log one stream-ov-db-swap line.
    unlink(logpath);
    rbx_bind_original = fake_rbx_bind_fn;
    rbx_prepare_original = fake_rbx_prepare_fn;
    rbx_statement_sql = fake_stmt_sql_fn;
    rbx_statement_db = fake_stmt_db_fn;
    rbx_sqlite.exec = ov_exec;
    rbx_sqlite.filename = ov_main;
    rbx_sqlite.db_readonly = ov_ro;
#ifdef SC_STREAM_OV_SQLITE_DBCONFIG_ENABLE_TRIGGER
    stream_ov_sqlite = q;
#endif
    sc_rbs_enabled = 1;
    shadow_analysis_enabled = 0;
    fake_stmt_db_ptr = mdb;
    fake_stmt_sql_str = SC_SHADOW_SELECT "?";
    fake_db_name_override = "/media/TESTSD/Engine Library/Database2/m.db";
    int dummy_stmt = 0;

    // Local SD track read: must leave PerformanceData and oa.log untouched.
    assert(rbx_bind(&dummy_stmt, 1, 10) == 0);
    assert_perf_hex(mdb, 10, "DEADBEEF/0102/CAFE/BABE/F00D");
    assert(file_count(logpath, "stream-ov-db-") == 0);

    // Analyzed streamed track on drive m.db: first bind swaps; 3 immediate repeat binds deduplicate.
    for (int k = 0; k < 4; k++) assert(rbx_bind(&dummy_stmt, 1, 11) == 0);
    assert_perf_hex(mdb, 11, want_perf);
    assert(file_count(logpath, "stream-ov-db-swap ") == 1);
    assert(file_count(logpath, "stream-ov-db-current ") == 0);
#endif

    // 5f. Complete OfflineAnalyzer oa_process outcome logging coverage
    unlink(logpath);
    oa_orig = fake_oa_orig;
    oa_orig_raw = stock_raw;
    oa_stream_ov_slot = (uintptr_t *)&oa_activate;
    uint16_t u16_audio[256], u16_mp4[256];
    struct oa_string s_audio = {NULL, u16_audio, (ssize_t)ascii_to_u16(audio, u16_audio, 256)};
    struct oa_string s_mp4 = {NULL, u16_mp4, (ssize_t)ascii_to_u16(am_mp4, u16_mp4, 256)};
    uchar prefs_main[32] = {0}, prefs_rgb[32] = {0};
    prefs_rgb[12] = 1;

    oa_orig_mode = 0;
    oa_process(fake_runner, &s_mp4, prefs_main, SC_STREAM_OV_BINS);
    oa_process(fake_runner, &s_audio, prefs_rgb, SC_STREAM_OV_BINS);
    touch_file(sc_path, sc, sc_len);
    oa_process(fake_runner, &s_audio, prefs_main, SC_STREAM_OV_BINS); // swap
    unlink(sc_path);
    oa_process(fake_runner, &s_audio, prefs_main, SC_STREAM_OV_BINS); // miss
    sc[30] ^= 0xff;
    touch_file(sc_path, sc, sc_len);
    sc[30] ^= 0xff;
    oa_process(fake_runner, &s_audio, prefs_main, SC_STREAM_OV_BINS); // bad
    oa_orig_mode = 1;
    oa_process(fake_runner, &s_audio, prefs_main, SC_STREAM_OV_BINS); // partial
    oa_orig_mode = 2;
    memset(fake_runner, 0, sizeof fake_runner);
    oa_process(fake_runner, &s_audio, prefs_main, SC_STREAM_OV_BINS); // stopped
    memset(fake_runner, 0, sizeof fake_runner);
    oa_orig_mode = 3;
    oa_process(fake_runner, &s_audio, prefs_main, SC_STREAM_OV_BINS); // passthrough
    oa_orig_mode = 4;
    oa_process(fake_runner, &s_audio, prefs_main, SC_STREAM_OV_BINS); // empty

    assert(file_count(logpath, "stream-ov-skip-ext ") == 1);
    assert(file_count(logpath, "stream-ov-skip-rgb ") == 1);
    assert(file_count(logpath, "stream-ov-swap ") == 1);
    assert(file_count(logpath, "stream-ov-miss ") == 1);
    assert(file_count(logpath, "stream-ov-bad ") == 1);
    assert(file_count(logpath, "stream-ov-partial ") == 1);
    assert(file_count(logpath, "stream-ov-stopped ") == 1);
    assert(file_count(logpath, "stream-ov-passthrough ") == 1);
    assert(file_count(logpath, "stream-ov-empty ") == 1);

    fake_db_name_override = NULL;
    sqlite3_close(mdb);

    // 6. Review-fix regressions (each fails on 77048943 and passes on head).
    run_bad_z_regression(tmp, ovdir, dldir, key, fp, stock_raw, peak_raw);
    run_real_schema_triggers_regression(tmp, ovdir, key, fp, peak_raw, valid_z, valid_z_len, valid_z_hex);
    run_identity_race_regression(tmp, ovdir, key, fp, peak_raw, valid_z, valid_z_len, valid_z_hex);
    run_no_terminal_signal_regression(audio, stock_raw);
    run_symlink_dl_regression(tmp, ovdir, key, stock_raw, peak_raw, valid_z, valid_z_len, logpath);
    run_progressive_pass_through_regression(ovdir, audio, fp, stock_raw, peak_raw, valid_z, valid_z_len, logpath);

    // 7. Extensionless drive m.db path (../../../data/downloads/TIDAL/<40hex>) resolves and upgrades.
    {
        char bare_db_path[256];
        snprintf(bare_db_path, sizeof bare_db_path, "%s/bare.db", tmp);
        sqlite3 *bdb = NULL;
        assert(sqlite3_open(bare_db_path, &bdb) == SQLITE_OK);
        char setup[1024];
        snprintf(setup, sizeof setup,
                 "CREATE TABLE Track (id INTEGER PRIMARY KEY, uri TEXT, label TEXT, path TEXT, isAnalyzed INTEGER);"
                 "CREATE TABLE PerformanceData (trackId INTEGER PRIMARY KEY, trackData BLOB, overviewWaveFormData BLOB, beatData BLOB, quickCues BLOB, loops BLOB);"
                 "INSERT INTO Track VALUES (1, 'streaming://TIDAL/Track/555', 'WebDAV', '../../../data/downloads/TIDAL/%s', 1);"
                 "INSERT INTO PerformanceData VALUES (1, X'deadbeef', X'0102', X'cafe', X'babe', X'f00d');",
                 key);
        assert(sqlite3_exec(bdb, setup, NULL, NULL, NULL) == SQLITE_OK);
        touch_file(sc_path, sc, sc_len);
        touch_file(ready_path, "", 0);
        fake_db_name_override = "/media/TESTSD/Engine Library/Database2/m.db";
        const char *rbare = sc_stream_ov_fill_track(&q, bdb, 1, NULL, 0);
        assert(rbare && !strcmp(rbare, "stream-ov-db-swap"));
        assert_perf_hex(bdb, 1, want_perf);
        fake_db_name_override = NULL;
        sqlite3_close(bdb);
        puts("case bare_hash_drive_mdb: PASS");
    }

    // 8. Stage 2b in-place streamed overview live-replay helpers + fail-closed OA replay.
    {
        char replay_path[512], arm_path[512], run_path[512];
        snprintf(replay_path, sizeof replay_path, "%s/%s.replay", ovdir, fp);
        snprintf(arm_path, sizeof arm_path, "%s/%s.replay.arm", ovdir, fp);
        snprintf(run_path, sizeof run_path, "%s/%s.replay.run", ovdir, fp);

        // Build valid EXPF v1 carrying peak_raw (3099 bytes).
        size_t expf_len = 16 + 4 + 20 + 4 + 4 + 4 + SC_STREAM_OV_RAW_LEN;
        uchar *expf = calloc(1, expf_len);
        assert(expf != NULL);
        memcpy(expf, "EXPF", 4);
        uint32_t ver = 1, lt = 20, lb = 4, lo = SC_STREAM_OV_RAW_LEN;
        double bpm = 128.0;
        memcpy(expf + 4, &ver, 4);
        memcpy(expf + 8, &bpm, 8);
        size_t off = 16;
        memcpy(expf + off, &lt, 4); off += 4;
        memset(expf + off, 0x11, lt); off += lt;
        memcpy(expf + off, &lb, 4); off += 4;
        memcpy(expf + off, "GRID", 4); off += lb;
        memcpy(expf + off, &lo, 4); off += 4;
        memcpy(expf + off, peak_raw, SC_STREAM_OV_RAW_LEN); off += SC_STREAM_OV_RAW_LEN;
        assert(off == expf_len);

        // Parse validation: reject bad ids, control bytes, non-download paths; accept valid download.
        long long parsed_id = 0;
        char parsed_path[PATH_MAX];
        char dgram[512];
        snprintf(dgram, sizeof dgram, "42\t%s", audio);
        assert(sc_stream_ov_replay_parse(dgram, strlen(dgram), &parsed_id, parsed_path, sizeof parsed_path));
        assert(parsed_id == 42 && !strcmp(parsed_path, audio));
        assert(!sc_stream_ov_replay_parse("0\t/tmp/a.mp3", 12, &parsed_id, parsed_path, sizeof parsed_path));
        assert(!sc_stream_ov_replay_parse("42\t/tmp/not-a-download.mp3", 26, &parsed_id, parsed_path, sizeof parsed_path));
        char bad_dgram[512];
        snprintf(bad_dgram, sizeof bad_dgram, "42\t%s\n", audio);
        assert(!sc_stream_ov_replay_parse(bad_dgram, strlen(bad_dgram), &parsed_id, parsed_path, sizeof parsed_path));

        // Ready + arm require both regular .replay.arm and valid EXPF .replay.
        unlink(replay_path);
        unlink(arm_path);
        unlink(run_path);
        assert(!sc_stream_ov_replay_ready(audio));
        touch_file(arm_path, fp, strlen(fp));
        assert(!sc_stream_ov_replay_ready(audio));
        touch_file(replay_path, expf, expf_len);
        assert(sc_stream_ov_replay_ready(audio));
        assert(sc_stream_ov_replay_arm(audio));
        assert(!sc_stream_ov_replay_arm(audio)); // one-shot arm
        assert(access(arm_path, F_OK) != 0 && access(run_path, F_OK) == 0);

        // Corrupt EXPF (peak byte > 127) must be rejected by ready/arm.
        expf[expf_len - 4] = 200;
        touch_file(replay_path, expf, expf_len);
        touch_file(arm_path, fp, strlen(fp));
        assert(!sc_stream_ov_replay_ready(audio));
        assert(!sc_stream_ov_replay_arm(audio));
        expf[expf_len - 4] = peak_raw[SC_STREAM_OV_RAW_LEN - 4];

#if !defined(__aarch64__)
        // End-to-end oa_process live replay: emits peak_raw directly without invoking oa_orig.
        unlink(logpath);
        touch_file(replay_path, expf, expf_len);
        unlink(arm_path);
        touch_file(run_path, fp, strlen(fp));
        oa_orig_mode = 99;
        emit_calls = 0;
        emit_len = 0;
        memset(emit_buf, 0, sizeof emit_buf);
        memset(fake_runner, 0, sizeof fake_runner);
        oa_process(fake_runner, &s_audio, prefs_main, SC_STREAM_OV_BINS);
        assert(emit_len == SC_STREAM_OV_RAW_LEN);
        assert(memcmp(emit_buf, peak_raw, SC_STREAM_OV_RAW_LEN) == 0);
        assert(access(run_path, F_OK) != 0 && access(replay_path, F_OK) != 0);
        assert(file_count(logpath, "stream-ov-replayed ") == 1);

        // Fail-closed: corrupt .replay with armed .replay.run logs stream-ov-replay-bad and skips stock analysis.
        unlink(logpath);
        touch_file(replay_path, "CORRUPT", 7);
        touch_file(run_path, fp, strlen(fp));
        emit_len = 0;
        oa_orig_mode = 0;
        oa_process(fake_runner, &s_audio, prefs_main, SC_STREAM_OV_BINS);
        assert(emit_len == 0);
        assert(access(run_path, F_OK) != 0 && access(replay_path, F_OK) != 0);
        assert(file_count(logpath, "stream-ov-replay-bad ") == 1);
#else
        char got_replay[PATH_MAX];
        assert(sc_stream_ov_replay_consume(audio, got_replay, sizeof got_replay));
        assert(!strcmp(got_replay, replay_path));
        assert(!sc_stream_ov_replay_consume(audio, got_replay, sizeof got_replay));
        unlink(replay_path);
#endif
        free(expf);
        puts("case stream_ov_live_replay: PASS");
    }

    puts("test_stream_overview PASS");
    return 0;
}
