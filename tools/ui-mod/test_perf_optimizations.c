/* Unit & invariant tests for Lane E performance, memory, and wake-up optimizations.
 * Build armhf:
 *   arm-linux-gnueabihf-gcc -O2 -Wall -Wextra -Werror tools/ui-mod/test_perf_optimizations.c deps-sqlite/sqlite3.o -ldl -lpthread -lm -o /tmp/test_perf_armhf
 * Build aarch64:
 *   gcc -O2 -Wall -Wextra -Werror tools/ui-mod/test_perf_optimizations.c -lsqlite3 -ldl -lpthread -lm -o /tmp/test_perf_a64
 */
#define ENGINE_UI_HOOK_TEST
int hook_test_engine = 1;
#include "engine_ui_hook.c"
#include <assert.h>
#include <sqlite3.h>

static long read_rss_anon_kb(void) {
    FILE *f = fopen("/proc/self/status", "r");
    if (!f) return -1;
    char line[256];
    long val = -1;
    while (fgets(line, sizeof line, f)) {
        if (!strncmp(line, "RssAnon:", 8)) {
            val = strtol(line + 8, NULL, 10);
            break;
        }
    }
    fclose(f);
    return val;
}

static long long query_i64(sqlite3 *db, const char *sql) {
    sqlite3_stmt *s = NULL;
    assert(sqlite3_prepare_v2(db, sql, -1, &s, NULL) == SQLITE_OK);
    assert(sqlite3_step(s) == SQLITE_ROW);
    long long v = sqlite3_column_int64(s, 0);
    sqlite3_finalize(s);
    return v;
}

static long long query_i64_or(sqlite3 *db, const char *sql, long long if_empty) {
    sqlite3_stmt *s = NULL;
    assert(sqlite3_prepare_v2(db, sql, -1, &s, NULL) == SQLITE_OK);
    int rc = sqlite3_step(s);
    assert(rc == SQLITE_ROW || rc == SQLITE_DONE);
    long long v = (rc == SQLITE_ROW) ? sqlite3_column_int64(s, 0) : if_empty;
    sqlite3_finalize(s);
    return v;
}

static void write_file_text(const char *path, const char *body) {
    char tmp[PATH_MAX];
    size_t plen = strlen(path);
    assert(plen + 5 <= sizeof tmp);
    memcpy(tmp, path, plen);
    memcpy(tmp + plen, ".tmp", 5);
    FILE *f = fopen(tmp, "w");
    assert(f && fputs(body, f) >= 0 && fclose(f) == 0);
    assert(rename(tmp, path) == 0);
}

static int exec_bridge(void *db, const char *sql, int (*cb)(void *, int, char **, char **), void *arg, char **err) {
    return sqlite3_exec((sqlite3 *)db, sql, cb, arg, err);
}

static void mkdir_p_test(const char *path) {
    char tmp[512];
    assert(strlen(path) < sizeof tmp);
    snprintf(tmp, sizeof tmp, "%s", path);
    for (char *p = tmp + 1; *p; p++) {
        if (*p == '/') {
            *p = '\0';
            if (mkdir(tmp, 0700) != 0) assert(errno == EEXIST);
            *p = '/';
        }
    }
    if (mkdir(tmp, 0700) != 0) assert(errno == EEXIST);
}

static void make_fake_sysfs(const char *root_in, char *sys_out, size_t sys_cap) {
    assert(strlen(root_in) + 16 < sys_cap);
    snprintf(sys_out, sys_cap, "%s/fake-sys", root_in);
    char d[512], f[768];

    snprintf(d, sizeof d, "%s/dev/block", sys_out);
    mkdir_p_test(d);

    /* 179:7 -> internal eMMC (mmcblk0p7, removable=0, device/type=MMC) */
    snprintf(d, sizeof d, "%s/devices/platform/mmc0/block/mmcblk0/mmcblk0p7", sys_out);
    mkdir_p_test(d);
    snprintf(d, sizeof d, "%s/devices/platform/mmc0/block/mmcblk0/device", sys_out);
    mkdir_p_test(d);
    snprintf(f, sizeof f, "%s/devices/platform/mmc0/block/mmcblk0/removable", sys_out);
    write_file_text(f, "0\n");
    snprintf(f, sizeof f, "%s/devices/platform/mmc0/block/mmcblk0/device/type", sys_out);
    write_file_text(f, "MMC\n");
    snprintf(f, sizeof f, "%s/devices/platform/mmc0/block/mmcblk0/mmcblk0p7/partition", sys_out);
    write_file_text(f, "7\n");
    snprintf(f, sizeof f, "%s/dev/block/179:7", sys_out);
    assert(symlink("../../devices/platform/mmc0/block/mmcblk0/mmcblk0p7", f) == 0);

    /* 179:65 -> removable SD card even when controller reports removable=0 */
    snprintf(d, sizeof d, "%s/devices/platform/mmc1/block/mmcblk1/mmcblk1p1", sys_out);
    mkdir_p_test(d);
    snprintf(d, sizeof d, "%s/devices/platform/mmc1/block/mmcblk1/device", sys_out);
    mkdir_p_test(d);
    snprintf(f, sizeof f, "%s/devices/platform/mmc1/block/mmcblk1/removable", sys_out);
    write_file_text(f, "0\n");
    snprintf(f, sizeof f, "%s/devices/platform/mmc1/block/mmcblk1/device/type", sys_out);
    write_file_text(f, "SD\n");
    snprintf(f, sizeof f, "%s/devices/platform/mmc1/block/mmcblk1/mmcblk1p1/partition", sys_out);
    write_file_text(f, "1\n");
    snprintf(f, sizeof f, "%s/dev/block/179:65", sys_out);
    assert(symlink("../../devices/platform/mmc1/block/mmcblk1/mmcblk1p1", f) == 0);

    /* 8:1 -> removable USB flash stick */
    snprintf(d, sizeof d, "%s/devices/platform/usb1/1-1/block/sda/sda1", sys_out);
    mkdir_p_test(d);
    snprintf(f, sizeof f, "%s/devices/platform/usb1/1-1/block/sda/removable", sys_out);
    write_file_text(f, "1\n");
    snprintf(f, sizeof f, "%s/devices/platform/usb1/1-1/block/sda/sda1/partition", sys_out);
    write_file_text(f, "1\n");
    snprintf(f, sizeof f, "%s/dev/block/8:1", sys_out);
    assert(symlink("../../devices/platform/usb1/1-1/block/sda/sda1", f) == 0);

    /* 8:17 -> external USB-SATA enclosure claiming removable=0 */
    snprintf(d, sizeof d, "%s/devices/platform/ff580000.usb/usb2/2-1/block/sdb/sdb1", sys_out);
    mkdir_p_test(d);
    snprintf(f, sizeof f, "%s/devices/platform/ff580000.usb/usb2/2-1/block/sdb/removable", sys_out);
    write_file_text(f, "0\n");
    snprintf(f, sizeof f, "%s/devices/platform/ff580000.usb/usb2/2-1/block/sdb/sdb1/partition", sys_out);
    write_file_text(f, "1\n");
    snprintf(f, sizeof f, "%s/dev/block/8:17", sys_out);
    assert(symlink("../../devices/platform/ff580000.usb/usb2/2-1/block/sdb/sdb1", f) == 0);

    /* 7:0 -> virtual loopback block device */
    snprintf(d, sizeof d, "%s/devices/virtual/block/loop0", sys_out);
    mkdir_p_test(d);
    snprintf(f, sizeof f, "%s/devices/virtual/block/loop0/removable", sys_out);
    write_file_text(f, "0\n");
    snprintf(f, sizeof f, "%s/dev/block/7:0", sys_out);
    assert(symlink("../../devices/virtual/block/loop0", f) == 0);

    /* 254:0 -> dm-crypt over internal eMMC (allowed), 254:1 -> dm over USB (rejected) */
    snprintf(d, sizeof d, "%s/devices/virtual/block/dm-0/slaves", sys_out);
    mkdir_p_test(d);
    snprintf(f, sizeof f, "%s/devices/virtual/block/dm-0/removable", sys_out);
    write_file_text(f, "0\n");
    snprintf(f, sizeof f, "%s/devices/virtual/block/dm-0/slaves/mmcblk0p7", sys_out);
    assert(symlink("../../../../../devices/platform/mmc0/block/mmcblk0/mmcblk0p7", f) == 0);
    snprintf(f, sizeof f, "%s/dev/block/254:0", sys_out);
    assert(symlink("../../devices/virtual/block/dm-0", f) == 0);

    snprintf(d, sizeof d, "%s/devices/virtual/block/dm-1/slaves", sys_out);
    mkdir_p_test(d);
    snprintf(f, sizeof f, "%s/devices/virtual/block/dm-1/removable", sys_out);
    write_file_text(f, "0\n");
    snprintf(f, sizeof f, "%s/devices/virtual/block/dm-1/slaves/sda1", sys_out);
    assert(symlink("../../../../../devices/platform/usb1/1-1/block/sda/sda1", f) == 0);
    snprintf(f, sizeof f, "%s/dev/block/254:1", sys_out);
    assert(symlink("../../devices/virtual/block/dm-1", f) == 0);
}

static void create_empty_track_db(const char *path) {
    sqlite3 *init = NULL;
    assert(sqlite3_open(path, &init) == SQLITE_OK);
    assert(sqlite3_exec(init, "CREATE TABLE IF NOT EXISTS Track(id INTEGER PRIMARY KEY);", NULL, NULL, NULL) == SQLITE_OK);
    sqlite3_close(init);
}

static void assert_mdb_pragmas_at(int line, const char *open_target, int want_cache, long long want_mmap) {
    sqlite3 *db = NULL;
    assert(sqlite3_open_v2(open_target, &db, SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE | SQLITE_OPEN_URI, NULL) == SQLITE_OK);
    void *dbp = db;
    tune_database(SQLITE_OK, open_target, &dbp);
    long long got_cache = query_i64(db, "PRAGMA main.cache_size");
    long long got_mmap = query_i64(db, "PRAGMA main.mmap_size");
    if (got_cache != want_cache || got_mmap != want_mmap) {
        fprintf(stderr, "line %d target=%s cache=%lld (want %d) mmap=%lld (want %lld)\n",
                line, open_target, got_cache, want_cache, got_mmap, want_mmap);
        assert(got_cache == want_cache && got_mmap == want_mmap);
    }
    sqlite3_close(db);
}
#define assert_mdb_pragmas(target, wc, wm) assert_mdb_pragmas_at(__LINE__, (target), (wc), (wm))

static void test_sqlite_adaptive_and_attach_isolation(const char *root_in) {
    char root[200];
    assert(strlen(root_in) < sizeof root);
    snprintf(root, sizeof root, "%.199s", root_in);

    char sys_root[320];
    make_fake_sysfs(root, sys_root, sizeof sys_root);

    char dbdir[320], hmpath[512];
    char non_internal_m[512], data_m[512], az01_int_m[512], int_m[512];
    char usb_m[512], sym_m[512], data2_m[512], az01_bad_m[512], sym_dir[320];

    snprintf(dbdir, sizeof dbdir, "%s/Database2", root);
    mkdir_p_test(dbdir);
    snprintf(non_internal_m, sizeof non_internal_m, "%s/m.db", dbdir);
    snprintf(hmpath, sizeof hmpath, "%s/hm.db", dbdir);
    create_empty_track_db(non_internal_m);
    create_empty_track_db(hmpath);

    snprintf(dbdir, sizeof dbdir, "%s/data/AppDataUser/Engine/Engine Library/Database2", root);
    mkdir_p_test(dbdir);
    snprintf(data_m, sizeof data_m, "%s/m.db", dbdir);
    create_empty_track_db(data_m);

    snprintf(dbdir, sizeof dbdir, "%s/media/az01-internal/Engine Library/Database2", root);
    mkdir_p_test(dbdir);
    snprintf(az01_int_m, sizeof az01_int_m, "%s/m.db", dbdir);
    create_empty_track_db(az01_int_m);

    snprintf(dbdir, sizeof dbdir, "%s/media/internal/Engine Library/Database2", root);
    mkdir_p_test(dbdir);
    snprintf(int_m, sizeof int_m, "%s/m.db", dbdir);
    create_empty_track_db(int_m);

    snprintf(dbdir, sizeof dbdir, "%s/media/usb1/Engine Library/Database2", root);
    mkdir_p_test(dbdir);
    snprintf(usb_m, sizeof usb_m, "%s/m.db", dbdir);
    create_empty_track_db(usb_m);

    snprintf(sym_dir, sizeof sym_dir, "%s/data/sym-escape/Database2", root);
    mkdir_p_test(sym_dir);
    snprintf(sym_m, sizeof sym_m, "%s/m.db", sym_dir);
    assert(symlink(usb_m, sym_m) == 0);

    snprintf(dbdir, sizeof dbdir, "%s/data2/Database2", root);
    mkdir_p_test(dbdir);
    snprintf(data2_m, sizeof data2_m, "%s/m.db", dbdir);
    create_empty_track_db(data2_m);

    snprintf(dbdir, sizeof dbdir, "%s/media/az01-internal-usb/Database2", root);
    mkdir_p_test(dbdir);
    snprintf(az01_bad_m, sizeof az01_bad_m, "%s/m.db", dbdir);
    create_empty_track_db(az01_bad_m);

    sqlite_exec_original = exec_bridge;

    struct {
        unsigned mem_mib;
        int want_m_cache;
        long long want_m_mmap;
    } cases[] = {
#if defined(__aarch64__)
        {2048, -24000, 33554432LL},
        {4096, -32000, 67108864LL},
#else
        {1024, -16000, 16777216LL},
        {2048, -24000, 33554432LL},
#endif
    };

    for (size_t i = 0; i < sizeof cases / sizeof *cases; i++) {
        sqlite_test_mem_mib = cases[i].mem_mib;
        hook_test_engine = 0;

        /* 0. With zero overrides, non-internal /tmp/.../m.db keeps mmap_size == 0 while still tuning cache_size */
        sqlite_internal_root_override = NULL;
        sqlite_sys_root_override = NULL;
        sqlite_test_dev_override_set = 0;
        assert_mdb_pragmas(non_internal_m, cases[i].want_m_cache, 0);

        /* Enable test internal root & sysfs device overrides */
        sqlite_internal_root_override = root;
        sqlite_sys_root_override = sys_root;
        sqlite_test_dev_override_set = 1;

        /* 1. Verified internal storage (/data, /media/az01-internal, /media/internal, dm over eMMC) gets mmap_size > 0 */
        sqlite_test_dev_major = 179;
        sqlite_test_dev_minor = 7;
        sqlite3 *db = NULL;
        assert(sqlite3_open(data_m, &db) == SQLITE_OK);
        void *dbp = db;
        tune_database(SQLITE_OK, data_m, &dbp);
        assert(query_i64(db, "PRAGMA main.cache_size") == cases[i].want_m_cache);
        assert(query_i64(db, "PRAGMA main.mmap_size") == cases[i].want_m_mmap);

        /* Multi-drive ATTACH isolation: main.mmap_size must NEVER bleed into attached DBs */
        for (int k = 1; k <= 3; k++) {
            char apath[512], asql[768];
            snprintf(apath, sizeof apath, "%s/drv%d.db", root, k);
            snprintf(asql, sizeof asql, "ATTACH DATABASE '%s' AS drv%d;", apath, k);
            assert(sqlite3_exec(db, asql, NULL, NULL, NULL) == SQLITE_OK);
            char qsql[64];
            snprintf(qsql, sizeof qsql, "PRAGMA drv%d.mmap_size", k);
            assert(query_i64(db, qsql) == 0);
        }
        sqlite3_close(db);

        assert_mdb_pragmas(az01_int_m, cases[i].want_m_cache, cases[i].want_m_mmap);
        assert_mdb_pragmas(int_m, cases[i].want_m_cache, cases[i].want_m_mmap);

        /* file:// URI form for internal storage resolves cleanly and gets mmap_size > 0 */
        char data_uri[600];
        snprintf(data_uri, sizeof data_uri, "file://%s", data_m);
        assert_mdb_pragmas(data_uri, cases[i].want_m_cache, cases[i].want_m_mmap);

        /* dm-0 over internal eMMC allowed; dm-1 over USB rejected */
        sqlite_test_dev_major = 254;
        sqlite_test_dev_minor = 0;
        assert_mdb_pragmas(data_m, cases[i].want_m_cache, cases[i].want_m_mmap);
        sqlite_test_dev_minor = 1;
        assert_mdb_pragmas(data_m, cases[i].want_m_cache, 0);

        /* 2. Removable paths, USB-spoofed /media/az01-internal labels, SD/USB-SATA/FUSE/loop, symlink escapes, prefix spoofs ALL get mmap_size == 0 */
        sqlite_test_dev_major = 179;
        sqlite_test_dev_minor = 7;
        assert_mdb_pragmas(usb_m, cases[i].want_m_cache, 0);
        assert_mdb_pragmas(sym_m, cases[i].want_m_cache, 0);
        assert_mdb_pragmas(data2_m, cases[i].want_m_cache, 0);
        assert_mdb_pragmas(az01_bad_m, cases[i].want_m_cache, 0);

        static const struct { unsigned maj, min; } bad_devs[] = {
            {8, 1},   /* USB stick removable=1 */
            {8, 17},  /* USB-SATA bridge claiming removable=0 */
            {179, 65},/* SD card reporting removable=0 */
            {7, 0},   /* loop0 */
            {0, 46},  /* FUSE / anon major=0 */
        };
        for (size_t d = 0; d < sizeof bad_devs / sizeof *bad_devs; d++) {
            sqlite_test_dev_major = bad_devs[d].maj;
            sqlite_test_dev_minor = bad_devs[d].min;
            assert_mdb_pragmas(az01_int_m, cases[i].want_m_cache, 0);
            assert_mdb_pragmas(data_m, cases[i].want_m_cache, 0);
        }

        sqlite_internal_root_override = NULL;
        sqlite_sys_root_override = NULL;
        sqlite_test_dev_override_set = 0;

        /* Auxiliary DB stays at bounded -8000 cache and mmap_size = 0 */
        assert(sqlite3_open(hmpath, &db) == SQLITE_OK);
        dbp = db;
        tune_database(SQLITE_OK, hmpath, &dbp);
        assert(query_i64(db, "PRAGMA main.cache_size") == -8000);
        assert(query_i64(db, "PRAGMA main.mmap_size") == 0);
        sqlite3_close(db);

        /* net:// remote DB stays at bounded -8000 cache and mmap_size = 0 */
        char netpath[512];
        snprintf(netpath, sizeof netpath, "%s/net_backing.db", root);
        assert(sqlite3_open(netpath, &db) == SQLITE_OK);
        dbp = db;
        tune_database(SQLITE_OK, "net://1234/VOL/Engine Library/Database2/m.db", &dbp);
        assert(query_i64(db, "PRAGMA main.cache_size") == -8000);
        assert(query_i64(db, "PRAGMA main.mmap_size") == 0);
        sqlite3_close(db);

        /* Memory / temp / empty DBs stay at SQLite defaults (-2000, 0 or empty rowset) */
        const char *mems[] = {":memory:", "file::memory:?cache=shared", "", NULL};
        for (size_t m = 0; m < sizeof mems / sizeof *mems; m++) {
            assert(sqlite3_open(":memory:", &db) == SQLITE_OK);
            dbp = db;
            tune_database(SQLITE_OK, mems[m], &dbp);
            assert(query_i64(db, "PRAGMA main.cache_size") == -2000);
            assert(query_i64_or(db, "PRAGMA main.mmap_size", 0) == 0);
            sqlite3_close(db);
        }
    }

    /* 3. Removable USB m.db still gets background page-cache prewarm safely even though mmap_size == 0 */
    hook_test_engine = 1;
    sqlite_test_mem_mib = 2048;
    db_prewarm_test_avail_set = 1;
    db_prewarm_test_avail_mib = 1024;
    unsigned long long warmed_before = __atomic_load_n(&db_prewarm_files_warmed, __ATOMIC_RELAXED);
    assert_mdb_pragmas(usb_m, -24000, 0);
    db_prewarm_wait_idle_for_test();
    assert(__atomic_load_n(&db_prewarm_files_warmed, __ATOMIC_RELAXED) == warmed_before + 1);
    db_prewarm_test_avail_set = 0;

    sqlite_test_mem_mib = 0;
    sqlite_internal_root_override = NULL;
    sqlite_sys_root_override = NULL;
    sqlite_test_dev_override_set = 0;
    puts("SQLite adaptive cache_size, strict internal-only mmap_size (USB SIGBUS-proof) & multi-drive ATTACH isolation: PASS");
}

static void test_prewarm_crash_proof(const char *root_in) {
    char root[256];
    assert(strlen(root_in) < sizeof root);
    snprintf(root, sizeof root, "%.255s", root_in);
    char pdir[512], dbdir[768], mpath[1024], other[1024], sym[1024];
    snprintf(dbdir, sizeof dbdir, "%s/prewarm/Database2", root);
    snprintf(pdir, sizeof pdir, "%s/prewarm", root);
    assert(mkdir(pdir, 0700) == 0);
    assert(mkdir(dbdir, 0700) == 0);
    snprintf(mpath, sizeof mpath, "%s/m.db", dbdir);
    snprintf(other, sizeof other, "%s/prewarm/tmp.db", root);
    snprintf(sym, sizeof sym, "%s/p.db", dbdir);

    /* Create a 512 KiB Database2/m.db */
    FILE *f = fopen(mpath, "wb");
    assert(f);
    unsigned char blk[4096];
    memset(blk, 0x5a, sizeof blk);
    for (int i = 0; i < 128; i++) assert(fwrite(blk, 1, sizeof blk, f) == sizeof blk);
    assert(fclose(f) == 0);
    f = fopen(other, "wb");
    assert(f && fwrite(blk, 1, sizeof blk, f) == sizeof blk && fclose(f) == 0);
    assert(symlink(mpath, sym) == 0);

    struct stat st_before;
    assert(stat(mpath, &st_before) == 0);

    db_prewarm_test_avail_set = 1;
    db_prewarm_test_avail_mib = 1024;
    sqlite_test_mem_mib = 2048;

    /* 1. Low-memory skip */
    __atomic_store_n(&db_prewarm_files_warmed, 0ULL, __ATOMIC_RELAXED);
    __atomic_store_n(&db_prewarm_bytes_warmed, 0ULL, __ATOMIC_RELAXED);
    __atomic_store_n(&db_prewarm_skipped_dedup, 0ULL, __ATOMIC_RELAXED);
    __atomic_store_n(&db_prewarm_skipped_mem, 0ULL, __ATOMIC_RELAXED);
    db_prewarm_test_avail_mib = 128;
    db_prewarm_enqueue(mpath);
    db_prewarm_wait_idle_for_test();
    assert(__atomic_load_n(&db_prewarm_skipped_mem, __ATOMIC_RELAXED) == 1);
    assert(__atomic_load_n(&db_prewarm_files_warmed, __ATOMIC_RELAXED) == 0);

    /* 2. Normal memory warms asynchronously & preserves exact file inode/mtime/size */
    db_prewarm_test_avail_mib = 1024;
    db_prewarm_enqueue(mpath);
    db_prewarm_wait_idle_for_test();
    assert(__atomic_load_n(&db_prewarm_files_warmed, __ATOMIC_RELAXED) == 1);
    assert(__atomic_load_n(&db_prewarm_bytes_warmed, __ATOMIC_RELAXED) == (unsigned long long)st_before.st_size);
    struct stat st_after;
    assert(stat(mpath, &st_after) == 0);
    assert(st_before.st_ino == st_after.st_ino && st_before.st_size == st_after.st_size &&
           st_before.st_mtim.tv_sec == st_after.st_mtim.tv_sec &&
           st_before.st_mtim.tv_nsec == st_after.st_mtim.tv_nsec);

    /* 3. Duplicate enqueue deduplicates without re-reading */
    db_prewarm_enqueue(mpath);
    db_prewarm_wait_idle_for_test();
    assert(__atomic_load_n(&db_prewarm_skipped_dedup, __ATOMIC_RELAXED) == 1);
    assert(__atomic_load_n(&db_prewarm_files_warmed, __ATOMIC_RELAXED) == 1);

    /* 4. Symlink rejected (O_NOFOLLOW) and non-Database2 ignored by sqlite_is_prewarm_db */
    assert(!sqlite_is_prewarm_db(other));
    db_prewarm_enqueue(sym);
    db_prewarm_wait_idle_for_test();
    assert(__atomic_load_n(&db_prewarm_files_warmed, __ATOMIC_RELAXED) == 1);

    /* 5. Queue overflow evicts oldest stale pending entry cleanly, coalesces dupes, tracks counter */
    __atomic_store_n(&db_prewarm_dropped_overflow, 0ULL, __ATOMIC_RELAXED);
    pthread_mutex_lock(&db_prewarm_mu);
    db_prewarm_test_hold = 1;
    pthread_mutex_unlock(&db_prewarm_mu);
    for (int i = 0; i < DB_PREWARM_QUEUE_CAP + 4; i++) {
        char qpath[768];
        snprintf(qpath, sizeof qpath, "%s/prewarm/missing-%02d.db", root, i);
        db_prewarm_enqueue(qpath);
    }
    char dup_qpath[768];
    snprintf(dup_qpath, sizeof dup_qpath, "%s/prewarm/missing-10.db", root);
    db_prewarm_enqueue(dup_qpath);
    pthread_mutex_lock(&db_prewarm_mu);
    assert((unsigned)(db_prewarm_tail - db_prewarm_head) == DB_PREWARM_QUEUE_CAP);
    assert(__atomic_load_n(&db_prewarm_dropped_overflow, __ATOMIC_RELAXED) == 4ULL);
    for (unsigned k = 0; k < DB_PREWARM_QUEUE_CAP; k++) {
        char want_q[768];
        snprintf(want_q, sizeof want_q, "%s/prewarm/missing-%02u.db", root, k + 4);
        assert(!strcmp(db_prewarm_queue[(db_prewarm_head + k) % DB_PREWARM_QUEUE_CAP], want_q));
    }
    db_prewarm_test_hold = 0;
    pthread_cond_broadcast(&db_prewarm_cv);
    pthread_mutex_unlock(&db_prewarm_mu);
    db_prewarm_wait_idle_for_test();
    assert(db_prewarm_head == db_prewarm_tail);

    db_prewarm_test_avail_set = 0;
    sqlite_test_mem_mib = 0;
    puts("Async page-cache prewarm (mem-gated, dedup, O_NOFOLLOW, overflow-safe, crash-safe): PASS");
}

static void test_bss_lazy_and_inotify_poll(const char *root_in) {
    char root[256];
    assert(strlen(root_in) < sizeof root);
    snprintf(root, sizeof root, "%.255s", root_in);
    static char sdir[512], spath[768], rpath[768], xpath[768], bpath[768];
    snprintf(sdir, sizeof sdir, "%s/poll", root);
    assert(mkdir(sdir, 0700) == 0);
    snprintf(spath, sizeof spath, "%s/settings.conf", sdir);
    snprintf(rpath, sizeof rpath, "%s/cfx.ready", sdir);
    snprintf(xpath, sizeof xpath, "%s/xruns", sdir);
    write_file_text(spath, "led_brightness=100\nfx_time_mode=ms\nfx_time_ms=500\n");

    const char *saved_board = product_code_path;
    snprintf(bpath, sizeof bpath, "%s/board", sdir);
    write_file_text(bpath, "JP21\n");
    product_code_path = bpath;
    four_deck_settings = spath;
    cfx_ready_path = rpath;
    alsa_xrun_path = xpath;

    /* Warm settings reader/stdio/QEMU translator before enabling FX and taking RssAnon delta */
    cfx_installed = 0;
    cfx_style = 0;
    cfx_ever_armed = 0;
#if !defined(__aarch64__)
    fx_selector_supported = 0;
    memset(px_unit_ever_armed, 0, sizeof px_unit_ever_armed);
#endif
    memset(&cfx_ready_state, 0, sizeof cfx_ready_state);
    lim_poll_once();

    cfx_installed = 1;
    cfx_style = 0;
    cfx_ever_armed = 0;
#if !defined(__aarch64__)
    fx_selector_supported = 1;
    memset(px_unit_ever_armed, 0, sizeof px_unit_ever_armed);
#endif
    memset(&cfx_ready_state, 0, sizeof cfx_ready_state);

    /* 1. Verify zero large .bss page faulting when Color FX / FX Selector / MS remain OFF */
    long rss0 = read_rss_anon_kb();
    lim_poll_once();
    long rss1 = read_rss_anon_kb();
    printf("  BSS lazy check (all-in-one FX OFF): RssAnon %ld -> %ld KiB (delta=%+ld KiB)\n",
           rss0, rss1, rss1 - rss0);
    assert(rss0 >= 0 && rss1 >= 0 && (rss1 - rss0) < 256);

    /* 2. Verify ready_touch reuses exact same inode on subsequent heartbeats (zero tmpfs churn) */
    struct stat r1, r2;
    assert(stat(rpath, &r1) == 0);
    cfx_ready_state.hb_ms = 0;
    cfx_poll();
    assert(stat(rpath, &r2) == 0);
    assert(r1.st_dev == r2.st_dev && r1.st_ino == r2.st_ino);

    /* Missing file recovery */
    assert(unlink(rpath) == 0);
    cfx_ready_state.hb_ms = 0;
    cfx_poll();
    assert(stat(rpath, &r2) == 0);

    /* 3. Start lim_poll and verify:
     *    a) idle wakeups are <= 4 over 2.0 s (1 Hz heartbeat, NOT 12.5 Hz = 25 wakeups!)
     *    b) writing settings.conf updates led_pct via inotify within < 50 ms
     *    c) enabling pioneer_fx=spiral prepares all CFX banks BEFORE publishing cfx_style */
    __atomic_store_n(&lim_poll_wakeups, 0ULL, __ATOMIC_RELAXED);
    start_thread(lim_poll);
    usleep(100000); /* let initial lim_poll_step finish and enter poll() */
    unsigned long long w0 = __atomic_load_n(&lim_poll_wakeups, __ATOMIC_RELAXED);
    sleep(2);
    unsigned long long w1 = __atomic_load_n(&lim_poll_wakeups, __ATOMIC_RELAXED);
    unsigned long long idle_wakes = w1 - w0;
    printf("  lim_poll idle wakeups in 2.0s (all-in-one): %llu\n", idle_wakes);
    assert(idle_wakes <= 4);

    write_file_text(spath, "led_brightness=42\npioneer_fx=spiral\n");
    int got_fast = 0;
    for (int i = 0; i < 40; i++) {
        if (__atomic_load_n(&led_pct, __ATOMIC_RELAXED) == 42 &&
            __atomic_load_n(&cfx_style, __ATOMIC_ACQUIRE) == SC_PFX_SPIRAL) {
            got_fast = 1;
            break;
        }
        usleep(5000);
    }
    assert(got_fast);
    for (unsigned i = 0; i < CFX_CHANNELS; i++) {
        assert(__atomic_load_n(&cfx_channels[i].dsp.bank_state[0], __ATOMIC_ACQUIRE) == SC_PFX_READY);
    }

    cfx_installed = 0;
    cfx_style = 0;
    cfx_ever_armed = 0;
#if !defined(__aarch64__)
    fx_selector_supported = 0;
    usleep(100000);
    unlink("/run/enginex-fx-selector.ready");
#endif
    product_code_path = saved_board;
    puts("BSS lazy fault, ready_touch zero inode churn, inotify <50ms wakeup & <=2Hz idle: PASS");
}

struct rbb_test_stmt {
    const char *sql;
    const char *db_file;
    int ncols;
    const char *names[3];
    int analyzed;
};
static const void *rt_blob(void *s, int c) { (void)s; (void)c; return NULL; }
static int rt_bytes(void *s, int c) { (void)s; (void)c; return 0; }
static int rt_int(void *s, int c) { return c == 1 ? ((struct rbb_test_stmt *)s)->analyzed : 10; }
static long long rt_int64(void *s, int c) { return c == 0 ? 10 : ((struct rbb_test_stmt *)s)->analyzed; }
static int rt_type(void *s, int c) { (void)s; return c == 0 ? 1 : 5; }
static int rt_count(void *s) { return ((struct rbb_test_stmt *)s)->ncols; }
static const char *rt_name(void *s, int c) { return ((struct rbb_test_stmt *)s)->names[c]; }
static void *rt_db(void *s) { return s; }
static const char *rt_sql(void *s) { return ((struct rbb_test_stmt *)s)->sql; }
static const char *rt_fname(void *db, const char *n) { (void)n; return ((struct rbb_test_stmt *)db)->db_file; }

static void test_rbb_epoch_and_prep_invalidation(const char *root_in) {
    char root[256];
    assert(strlen(root_in) < sizeof root);
    snprintf(root, sizeof root, "%.255s", root_in);
    char stick[512], elib[768], dbdir[1024], mdb[1536], idx[1536];
    snprintf(stick, sizeof stick, "%s/STICK", root);
    snprintf(dbdir, sizeof dbdir, "%s/Engine Library/Database2", stick);
    assert(mkdir(stick, 0700) == 0);
    assert(mkdir(root, 0700) != 0);
    snprintf(elib, sizeof elib, "%s/Engine Library", stick);
    assert(mkdir(elib, 0700) == 0);
    assert(mkdir(dbdir, 0700) == 0);
    snprintf(mdb, sizeof mdb, "%s/m.db", dbdir);
    snprintf(idx, sizeof idx, "%s/.rb-bridge-browse", dbdir);
    write_file_text(mdb, "");
    write_file_text(idx, "RBB1 e165a04a-ac0a-4912-bd11-d42e6acbbcf6\n"
                         "T\t10\t240.0\t44100\t/PIONEER/USBANLZ/P001/00000001/ANLZ0000.DAT\n");
    char root_slash[260];
    snprintf(root_slash, sizeof root_slash, "%s/", root);
    const char *saved_drives = sc_rbb_drives;
    sc_rbb_drives = root_slash;
    sc_rbb_note_path(mdb);

    sc_rbb_sq.col_blob = rt_blob; sc_rbb_sq.col_bytes = rt_bytes;
    sc_rbb_sq.col_int = rt_int; sc_rbb_sq.col_int64 = rt_int64;
    sc_rbb_sq.col_type = rt_type; sc_rbb_sq.col_count = rt_count;
    sc_rbb_sq.col_name = rt_name; sc_rbb_sq.db_handle = rt_db;
    sc_rbb_sq.sql = rt_sql; sc_rbb_sq.db_filename = rt_fname;

    char sql_buf[128];
    strcpy(sql_buf, "SELECT id, isAnalyzed, overviewWaveFormData FROM Track WHERE id = ?");
    struct rbb_test_stmt st = {
        .sql = sql_buf, .db_file = mdb, .ncols = 3,
        .names = {"id", "isAnalyzed", "overviewWaveFormData"}, .analyzed = 0,
    };

    /* 1. Thread rename through interposed prctl must invalidate TLS cache immediately */
    assert(prctl(PR_SET_NAME, "TrackLoad1", 0, 0, 0) == 0);
    assert(sc_rbb_column_int_hook(&st, 1) == 0);
    assert(prctl(PR_SET_NAME, "Thread (pooled)", 0, 0, 0) == 0);
    assert(sc_rbb_column_int_hook(&st, 1) == 1);

    /* 2. Bumping prep epoch + in-place SQL rewrite must invalidate stmt cache */
    __atomic_store_n(&sc_rbb_use_prep_epoch, 1, __ATOMIC_RELEASE);
    assert(sc_rbb_column_int_hook(&st, 1) == 1);
    strcpy(sql_buf, "SELECT id, isAnalyzed, overviewWaveFormData FROM Track WHERE path = ?");
    sc_rbb_bump_prep_epoch();
    assert(sc_rbb_column_int_hook(&st, 1) == 0);
    __atomic_store_n(&sc_rbb_use_prep_epoch, 0, __ATOMIC_RELEASE);

    sc_rbb_drives = saved_drives;
    assert(prctl(PR_SET_NAME, "main", 0, 0, 0) == 0);
    puts("rekordbox_browse TLS thread-epoch & prepare-epoch invalidation: PASS");
}

#if !defined(__aarch64__)
static int p1_stub_exec_calls;
static int p1_stub_fname_calls;
static const char *p1_stub_sql_ptr;
static const char *p1_stub_db_fname;
static int p1_stub_db_dummy;
static int p1_stub_stmt_dummy;

static int p1_stub_prepare_orig(void *db, const char *sql, int n, unsigned flags, void *old, void **stmt, const char **tail) {
    (void)db; (void)sql; (void)n; (void)flags; (void)old; (void)stmt; (void)tail;
    return 0;
}
static int p1_stub_bind_orig(void *stmt, int i, long long val) {
    (void)stmt; (void)i; (void)val;
    return 0;
}
static int p1_stub_bind_text_orig(void *stmt, int i, const char *text, int n, void (*dtor)(void *)) {
    (void)stmt; (void)i; (void)text; (void)n; (void)dtor;
    return 0;
}
static const char *p1_stub_stmt_sql(void *stmt) { (void)stmt; return p1_stub_sql_ptr; }
static void *p1_stub_stmt_db(void *stmt) { (void)stmt; return &p1_stub_db_dummy; }
static const char *p1_stub_db_filename(void *db, const char *name) {
    (void)db; (void)name;
    p1_stub_fname_calls++;
    return p1_stub_db_fname;
}
static int p1_stub_exec(void *db, const char *sql, int (*cb)(void *, int, char **, char **), void *arg, char **err) {
    (void)db; (void)sql; (void)cb; (void)arg; (void)err;
    p1_stub_exec_calls++;
    return 0;
}
#endif

static void test_sql_prefix_and_hooks(const char *root_in) {
    char root[256];
    assert(strlen(root_in) < sizeof root);
    snprintf(root, sizeof root, "%.255s", root_in);

    /* 1. Low-level sc_sql_* helpers: whitespace, -- line & block comments, case-insensitivity, fail-closed bounds */
    assert(!sc_sql_skip_ws_and_comments(NULL));
    int rem = -1;
    const char *s = sc_sql_skip_ws_and_comments_n(" \t\r\n-- line comment\n  /* block comment */  SeLeCt 1", -1, &rem);
    assert(s && rem == -1 && sc_sql_istarts_with(s, "SELECT 1"));
    const char non_nul[] = {' ', '/', '*', ' ', 'c', ' ', '*', '/', '\n', 's', 'e', 'l', 'e', 'c', 't', 'X'};
    s = sc_sql_skip_ws_and_comments_n(non_nul, 15, &rem);
    assert(s && rem == 6 && sc_sql_istarts_with_n(s, rem, "SELECT", 6));
    assert(!sc_sql_istarts_with_n(s, 5, "SELECT", 6));

    /* Unterminated comments must fail closed (zero remainder, never match) */
    s = sc_sql_skip_ws_and_comments_n("/* unterminated SELECT 1", -1, &rem);
    assert(s && *s == '\0' && !sc_sql_istarts_with(s, "SELECT"));
    s = sc_sql_skip_ws_and_comments_n("/* unterminated SELECT 1", 24, &rem);
    assert(rem == 0 && !sc_sql_istarts_with_n(s, rem, "SELECT", 6));
    s = sc_sql_skip_ws_and_comments_n("-- comment SELECT 1", -1, &rem);
    assert(s && *s == '\0' && !sc_sql_istarts_with(s, "SELECT"));
    assert(sc_sql_istrstr("select id from Track where t.path = ?", " WHERE T.PATH = ?") != NULL);

    /* Trailing whitespace, semicolons, and comments validator */
    static const char *const valid_trails[] = {
        "",
        " ; \t\r\n",
        " /* comment */",
        " -- comment",
        "; /* comment */",
        " -- line1\n /* why? */ ; -- tail",
        "/* why? */",
    };
    for (size_t i = 0; i < sizeof valid_trails / sizeof *valid_trails; i++) {
        assert(sc_sql_only_trailing_ws_semi_comments(valid_trails[i]));
    }
    static const char *const bad_trails[] = {
        " /* unterminated",
        " /*/",
        " AND 1=1",
        " /* ok */ AND 1=1",
        " -- ok\n AND 1=1",
        " -",
        " /",
    };
    for (size_t i = 0; i < sizeof bad_trails / sizeof *bad_trails; i++) {
        assert(!sc_sql_only_trailing_ws_semi_comments(bad_trails[i]));
    }
    const char bounded_trail[] = " /* ok */ junk";
    assert(sc_sql_only_trailing_ws_semi_comments_n(bounded_trail, bounded_trail + 9));
    assert(!sc_sql_only_trailing_ws_semi_comments_n(bounded_trail, bounded_trail + 7));
    assert(!sc_sql_only_trailing_ws_semi_comments(NULL));

#if !defined(__aarch64__)
    static const char *const inline_variants[] = {
        "   SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = 16449",
        "\t\r\nSELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = 16449 ; ",
        "/* leading block */ SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = 16449",
        "-- leading line\n\tSELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = 16449",
        " \n-- line1\n /* block2 */  select trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = 16449",
        "/* mixed */ SeLeCt trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops fRoM PerformanceData wHeRe trackId = 16449",
        "SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = 16449 /* comment */",
        "SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = 16449 -- comment",
        "SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = 16449; /* comment */",
    };
    for (size_t i = 0; i < sizeof inline_variants / sizeof *inline_variants; i++) {
        assert(sc_rbx_analysis_track(inline_variants[i], -1) == 16449);
    }
    assert(sc_rbx_analysis_track("/* c */ select trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops from PerformanceData where trackId = 77 junk", 162) == 77);
    static const char tail_slice[] = "SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = 77 /* ok */";
    char tail_buf[sizeof tail_slice + 16];
    snprintf(tail_buf, sizeof tail_buf, "%s junk", tail_slice);
    assert(sc_rbx_analysis_track(tail_buf, (int)(sizeof tail_slice - 1)) == 77);
    assert(!sc_rbx_analysis_track(tail_buf, (int)(sizeof tail_slice - 3)));
    assert(!sc_rbx_analysis_track("/* unterminated SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = 16449", -1));
    assert(!sc_rbx_analysis_track("SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = 16449 /* unterminated", -1));
    assert(!sc_rbx_analysis_track("SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = 16449 AND 1=1", -1));

    static const char *const bound_variants[] = {
        "  select trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops from PerformanceData where trackId = ?",
        "/* lead */\n\tSeLeCt trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = ? ;\t",
        "-- lead\n  SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = ?",
        "SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = ? /* comment */",
        "SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = ? -- comment",
        "SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = ?; /* comment */",
    };
    for (size_t i = 0; i < sizeof bound_variants / sizeof *bound_variants; i++) {
        assert(sc_rbx_analysis_bound(bound_variants[i]));
    }
    assert(!sc_rbx_analysis_bound("/* unterminated SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = ?"));
    assert(!sc_rbx_analysis_bound("SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = ? /* comment"));
    assert(!sc_rbx_analysis_bound("SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = ? AND 1=1"));
    assert(!sc_rbx_analysis_bound("SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = ? /* ok */ AND 1=1"));

    static const char *const shadow_variants[] = {
        "  select t.id, t.playOrder, t.length, t.bpm, t.year, t.path, t.isAnalyzed from Track as t where t.id = ?",
        "/* c */\n-- d\n\tSeLeCt t.id, t.playOrder, t.length, t.bpm, t.year, t.path, t.isAnalyzed FROM Track AS t WHERE t.id = ? ; ",
        "SELECT t.id, t.playOrder, t.length, t.bpm, t.year, t.path, t.isAnalyzed FROM Track AS t WHERE t.id = ? /* why? */",
        "SELECT t.id, t.playOrder, t.length, t.bpm, t.year, t.path, t.isAnalyzed FROM Track AS t WHERE t.id = ? -- comment",
        "SELECT t.id, t.playOrder, t.length, t.bpm, t.year, t.path, t.isAnalyzed FROM Track AS t WHERE t.id = ?; /* comment */",
    };
    for (size_t i = 0; i < sizeof shadow_variants / sizeof *shadow_variants; i++) {
        assert(sc_shadow_analysis_bound(shadow_variants[i]));
    }
    assert(!sc_shadow_analysis_bound("SELECT t.id, t.playOrder, t.length, t.bpm, t.year, t.path, t.isAnalyzed FROM Track AS t WHERE t.id = ? /* unterminated"));
    assert(!sc_shadow_analysis_bound("SELECT t.id, t.playOrder, t.length, t.bpm, t.year, t.path, t.isAnalyzed FROM Track AS t WHERE t.id = ? AND 1=1"));

    static const char *const stage_variants[] = {
        "  select t.id, t.playOrder, t.length, t.bpm, t.year, t.path, t.isAnalyzed from Track as t where t.path = ?",
        "/* c */ -- d\nSeLeCt t.id, t.playOrder, t.length, t.bpm, t.year, t.path, t.isAnalyzed FROM Track AS t WHERE t.path = ? or t.path = ? ;",
        "SELECT t.id, t.playOrder, t.length, t.bpm, t.year, t.path, t.isAnalyzed FROM Track AS t WHERE t.path = ? /* comment */",
        "SELECT t.id, t.playOrder, t.length, t.bpm, t.year, t.path, t.isAnalyzed FROM Track AS t WHERE t.path = ? -- comment",
        "SELECT t.id, t.playOrder, t.length, t.bpm, t.year, t.path, t.isAnalyzed FROM Track AS t WHERE t.path = ? OR t.path = ?; /* why? */",
    };
    assert(sc_rbs_path_bound(stage_variants[0]) == 1);
    assert(sc_rbs_path_bound(stage_variants[1]) == 2);
    assert(sc_rbs_path_bound(stage_variants[2]) == 1);
    assert(sc_rbs_path_bound(stage_variants[3]) == 1);
    assert(sc_rbs_path_bound(stage_variants[4]) == 2);
    assert(!sc_rbs_path_bound("/* unterminated SELECT t.id, t.playOrder, t.length, t.bpm, t.year, t.path, t.isAnalyzed FROM Track AS t WHERE t.path = ?"));
    assert(!sc_rbs_path_bound("SELECT t.id, t.playOrder, t.length, t.bpm, t.year, t.path, t.isAnalyzed FROM Track AS t WHERE t.path = ? /* comment"));
    assert(!sc_rbs_path_bound("SELECT t.id, t.playOrder, t.length, t.bpm, t.year, t.path, t.isAnalyzed FROM Track AS t WHERE t.path = ? AND 1=1"));
    assert(!sc_rbs_path_bound("SELECT t.id, t.playOrder, t.length, t.bpm, t.year, t.path, t.isAnalyzed FROM Track AS t WHERE t.path = ? -- ok\n AND 1=1"));

    /* Direct rbx_prepare / rbx_bind / rbx_bind_text outer guard dispatch tests */
    char rbx_dir[512], load_mark[768];
    snprintf(rbx_dir, sizeof rbx_dir, "%s/p1-rbx", root);
    mkdir_p_test(rbx_dir);
    snprintf(load_mark, sizeof load_mark, "%s/.loading", rbx_dir);
    write_file_text(load_mark, "");

    const char *saved_rbx_dir = sc_rbx_dir;
    const char *saved_rbx_drives = sc_rbx_drives;
    sqlite_prepare_fn saved_prep = rbx_prepare_original;
    sqlite_bind_int64_fn saved_bind = rbx_bind_original;
    sqlite_bind_text_fn saved_btext = rbx_bind_text_original;
    const char *(*saved_sql_fn)(void *) = rbx_statement_sql;
    void *(*saved_db_fn)(void *) = rbx_statement_db;
    struct sc_rbx_sqlite saved_sq = rbx_sqlite;
    int saved_rbs = sc_rbs_enabled;
    int saved_shadow = shadow_analysis_enabled;

    sc_rbx_dir = rbx_dir;
    sc_rbx_drives = "/media/";
    rbx_prepare_original = p1_stub_prepare_orig;
    rbx_bind_original = p1_stub_bind_orig;
    rbx_bind_text_original = p1_stub_bind_text_orig;
    rbx_statement_sql = p1_stub_stmt_sql;
    rbx_statement_db = p1_stub_stmt_db;
    rbx_sqlite.exec = p1_stub_exec;
    rbx_sqlite.filename = p1_stub_db_filename;
    p1_stub_db_fname = "/data/AppDataUser/Engine/Engine Library/Database2/stm.db";
    sc_rbs_enabled = 0;
    shadow_analysis_enabled = 0;

    void *dummy_stmt = NULL;
    const char *dummy_tail = NULL;
    p1_stub_exec_calls = 0;
    for (size_t i = 0; i < sizeof inline_variants / sizeof *inline_variants; i++) {
        rbx_prepare(&p1_stub_db_dummy, inline_variants[i], -1, 0, NULL, &dummy_stmt, &dummy_tail);
    }
    assert(p1_stub_exec_calls == (int)(sizeof inline_variants / sizeof *inline_variants));
    /* Non-matching or unterminated SQL must not reach SQLite exec */
    rbx_prepare(&p1_stub_db_dummy, "/* bad SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = 16449", -1, 0, NULL, &dummy_stmt, &dummy_tail);
    rbx_prepare(&p1_stub_db_dummy, "  /* ok */ INSERT INTO PerformanceData VALUES(1)", -1, 0, NULL, &dummy_stmt, &dummy_tail);
    assert(p1_stub_exec_calls == (int)(sizeof inline_variants / sizeof *inline_variants));

    p1_stub_exec_calls = 0;
    for (size_t i = 0; i < sizeof bound_variants / sizeof *bound_variants; i++) {
        p1_stub_sql_ptr = bound_variants[i];
        rbx_bind(&p1_stub_stmt_dummy, 1, 16449);
    }
    assert(p1_stub_exec_calls == (int)(sizeof bound_variants / sizeof *bound_variants));
    p1_stub_sql_ptr = "-- commented SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = ?";
    rbx_bind(&p1_stub_stmt_dummy, 1, 16449);
    p1_stub_sql_ptr = "SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = ? AND 1=1";
    rbx_bind(&p1_stub_stmt_dummy, 1, 16449);
    assert(p1_stub_exec_calls == (int)(sizeof bound_variants / sizeof *bound_variants));

    sc_rbs_enabled = 1;
    p1_stub_db_fname = "/media/USB1/Engine Library/Database2/m.db";
    p1_stub_fname_calls = 0;
    for (size_t i = 0; i < sizeof stage_variants / sizeof *stage_variants; i++) {
        p1_stub_sql_ptr = stage_variants[i];
        rbx_bind_text(&p1_stub_stmt_dummy, 1, "../Music/a.mp3", -1, NULL);
    }
    assert(p1_stub_fname_calls == (int)(sizeof stage_variants / sizeof *stage_variants));
    p1_stub_sql_ptr = "/* unterminated SELECT t.id, t.playOrder, t.length, t.bpm, t.year, t.path, t.isAnalyzed FROM Track AS t WHERE t.path = ?";
    rbx_bind_text(&p1_stub_stmt_dummy, 1, "../Music/a.mp3", -1, NULL);
    p1_stub_sql_ptr = "SELECT t.id, t.playOrder, t.length, t.bpm, t.year, t.path, t.isAnalyzed FROM Track AS t WHERE t.path = ? AND 1=1";
    rbx_bind_text(&p1_stub_stmt_dummy, 1, "../Music/a.mp3", -1, NULL);
    assert(p1_stub_fname_calls == (int)(sizeof stage_variants / sizeof *stage_variants));

    sc_rbx_dir = saved_rbx_dir;
    sc_rbx_drives = saved_rbx_drives;
    rbx_prepare_original = saved_prep;
    rbx_bind_original = saved_bind;
    rbx_bind_text_original = saved_btext;
    rbx_statement_sql = saved_sql_fn;
    rbx_statement_db = saved_db_fn;
    rbx_sqlite = saved_sq;
    sc_rbs_enabled = saved_rbs;
    shadow_analysis_enabled = saved_shadow;
#endif
    puts("SQL prefix guards & matchers (whitespace, --/block comments, case-insensitive, bounds): PASS");
}

static void test_stream_overview_neg_cache(const char *root_in) {
    char root[256], ovdir[512], dldir[512];
    assert(strlen(root_in) < sizeof root);
    snprintf(root, sizeof root, "%.255s", root_in);
    snprintf(ovdir, sizeof ovdir, "%s/ov-cache-dir", root);
    snprintf(dldir, sizeof dldir, "%s/ov-cache-dl", root);

    const char *saved_ov = sc_stream_ov_dir;
    const char *saved_dl = sc_stream_ov_downloads;
    sc_stream_ov_dir = ovdir;
    sc_stream_ov_downloads = dldir;
    sc_stream_ov_invalidate_neg_cache();

    /* 1. Missing dir populates negative cache; a distinct newly inserted drive bypasses immediately (0 ms delay) */
    assert(sc_stream_ov_dirs_present_for("/media/USB1/Engine Library/Database2/m.db") == 0);
    assert(mkdir(ovdir, 0700) == 0);
    assert(sc_stream_ov_dirs_present_for("/media/USB2/Engine Library/Database2/m.db") == 1);

    /* 2. Explicit invalidation (called from tune_database on open) also clears same-drive negative cache immediately */
    assert(rmdir(ovdir) == 0);
    sc_stream_ov_invalidate_neg_cache();
    assert(sc_stream_ov_dirs_present_for("/media/USB2/Engine Library/Database2/m.db") == 0);
    assert(mkdir(ovdir, 0700) == 0);
    sc_stream_ov_invalidate_neg_cache();
    assert(sc_stream_ov_dirs_present_for("/media/USB2/Engine Library/Database2/m.db") == 1);

    /* 3. Negative cache TTL expires in <= 1s (550ms) even without DB change or invalidation */
    assert(rmdir(ovdir) == 0);
    sc_stream_ov_invalidate_neg_cache();
    assert(sc_stream_ov_dirs_present_for("/media/USB2/Engine Library/Database2/m.db") == 0);
    assert(mkdir(ovdir, 0700) == 0);
    usleep(550000);
    assert(sc_stream_ov_dirs_present_for("/media/USB2/Engine Library/Database2/m.db") == 1);

    sc_stream_ov_dir = saved_ov;
    sc_stream_ov_downloads = saved_dl;
    sc_stream_ov_invalidate_neg_cache();
    puts("stream_overview negative dir cache invalidation (per-drive, open-reset, <=1s TTL): PASS");
}

int main(void) {
    char root[] = "/tmp/perf-opt-test-XXXXXX";
    assert(mkdtemp(root) != NULL);

    test_sqlite_adaptive_and_attach_isolation(root);
    test_prewarm_crash_proof(root);
    test_sql_prefix_and_hooks(root);
    test_stream_overview_neg_cache(root);
    test_bss_lazy_and_inotify_poll(root);
    test_rbb_epoch_and_prep_invalidation(root);

    char cmd[PATH_MAX + 32];
    snprintf(cmd, sizeof cmd, "rm -rf '%s'", root);
    assert(system(cmd) == 0);
    puts("test_perf_optimizations: ALL PASS");
    return 0;
}
