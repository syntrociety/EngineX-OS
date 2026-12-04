// cc -O2 -Wall -Wextra -Werror -fsanitize=address,undefined test_shadow_analysis.c -lsqlite3 -o test_shadow_analysis
#define _GNU_SOURCE
#include <assert.h>
#include <sqlite3.h>
#include "shadow_analysis.h"

static int exec_sql(void *db, const char *sql, int (*row)(void *, int, char **, char **), void *arg, char **err) {
    return sqlite3_exec(db, sql, row, arg, err);
}

static const char *filename(void *db, const char *name) {
    return sqlite3_db_filename(db, name);
}

static sqlite3 *library(const char *file) {
    sqlite3 *db = NULL;
    assert(sqlite3_open(file, &db) == SQLITE_OK);
    assert(sqlite3_exec(db,
        "CREATE TABLE Track(id INTEGER PRIMARY KEY, path TEXT, isAnalyzed INTEGER DEFAULT 0,"
        " isBeatGridLocked INTEGER DEFAULT 0);"
        "CREATE TABLE PerformanceData(trackId INTEGER PRIMARY KEY, trackData BLOB, overviewWaveFormData BLOB,"
        " beatData BLOB, quickCues BLOB, loops BLOB, thirdPartySourceId INTEGER, activeOnLoadLoops INTEGER);"
        "INSERT INTO Track(id,path) VALUES(1,'" SC_SHADOW_REL "peer-f012/Contents/L''ete.wav'),"
        "(2,'../../../../music/local.wav'),(3,'" SC_SHADOW_REL "peer-f012/missing.wav'),"
        "(4,'" SC_SHADOW_REL "peer-f012/../outside.wav'),(5,'" SC_SHADOW_REL "peer-f012/corrupt.wav');"
        "INSERT INTO PerformanceData(trackId) VALUES(1),(2),(3),(4),(5);",
        NULL, NULL, NULL) == SQLITE_OK);
    return db;
}

static void check_flags(sqlite3 *db, int analysed_id) {
    sqlite3_stmt *stmt = NULL;
    assert(sqlite3_prepare_v2(db, "SELECT id,isAnalyzed,isBeatGridLocked FROM Track ORDER BY id", -1, &stmt, NULL) == SQLITE_OK);
    for (int id = 1; id <= 5; id++) {
        assert(sqlite3_step(stmt) == SQLITE_ROW && sqlite3_column_int(stmt, 0) == id);
        assert(sqlite3_column_int(stmt, 1) == (id == analysed_id));
        assert(sqlite3_column_int(stmt, 2) == 0);
    }
    assert(sqlite3_step(stmt) == SQLITE_DONE);
    sqlite3_finalize(stmt);
}

static void write_file(const char *path, const void *b, size_t n) {
    FILE *out = fopen(path, "wb");
    assert(out && fwrite(b, 1, n, out) == n && !fclose(out));
}

// Offline Library: a prepared hardlink with its RBXA1 sidecar fills like a peer copy, even
// with no shadow-v3 directory, and nothing outside <offline>/<dir>/<file> is ever read.
static void test_offline_library(const struct sc_shadow_sqlite *api) {
    static const unsigned char payload[] = "RBXA1"
        "\5\0\0\0" "track" "\5\0\0\0" "waves" "\5\0\0\0" "beats" "\4\0\0\0" "cues" "\4\0\0\0" "loop";
    char dir[] = "/tmp/offline-analysis-XXXXXX", root[64], shadow[64], album[128], nested[128], escape[128];
    char m[64], usb[64], file[256], sidecar[256];
    assert(mkdtemp(dir));
    snprintf(root, sizeof root, "%s/Offline", dir);
    snprintf(shadow, sizeof shadow, "%s/shadow-v3", dir); // never created
    snprintf(album, sizeof album, "%s/spotify-4ziPahBp4ihbHFQaoutnRx", root);
    snprintf(nested, sizeof nested, "%s/a", root);
    snprintf(escape, sizeof escape, "%s/a/b", root);
    snprintf(m, sizeof m, "%s/m.db", dir);
    snprintf(usb, sizeof usb, "%s/usb.db", dir);
    assert(!mkdir(root, 0700) && !mkdir(album, 0700) && !mkdir(nested, 0700) && !mkdir(escape, 0700));
    sc_shadow_root = shadow;
    sc_offline_root = root;
    sc_shadow_library = m;

    assert(sc_offline_rel_path("spotify-4ziPahBp4ihbHFQaoutnRx/Acronym - Hydraulic Fracturing.flac"));
    assert(!sc_offline_rel_path("../x.flac") && !sc_offline_rel_path("./x.flac") && !sc_offline_rel_path("/x.flac"));
    assert(!sc_offline_rel_path("a/b/c.flac") && !sc_offline_rel_path("bad dir/x.flac") && !sc_offline_rel_path("a/..") &&
           !sc_offline_rel_path("a/.") && !sc_offline_rel_path("a/") && !sc_offline_rel_path("a") &&
           !sc_offline_rel_path("a/x\x01.flac") && !sc_offline_rel_path("a/x\x7f.flac"));
    char long_dir[200];
    memset(long_dir, 'a', 129);
    strcpy(long_dir + 129, "/x.flac");
    assert(!sc_offline_rel_path(long_dir));
    strcpy(long_dir + 128, "/x.flac");
    assert(sc_offline_rel_path(long_dir));

    // Sidecars wherever a rejected path would resolve, so only the validator keeps them out.
    snprintf(sidecar, sizeof sidecar, "%s/Acronym - Hydraulic Fracturing.flac.analysis", album);
    write_file(sidecar, payload, sizeof payload - 1);
    snprintf(file, sizeof file, "%s/b/c.flac.analysis", nested);
    write_file(file, payload, sizeof payload - 1);
    snprintf(file, sizeof file, "%s/x.flac.analysis", dir); // <root>/../x.flac
    write_file(file, payload, sizeof payload - 1);
    snprintf(file, sizeof file, "%s/x\x01.flac.analysis", nested);
    write_file(file, payload, sizeof payload - 1);

    sqlite3 *dbs[2];
    const char *files[2] = {m, usb};
    for (int i = 0; i < 2; i++) {
        assert(sqlite3_open(files[i], &dbs[i]) == SQLITE_OK);
        assert(sqlite3_exec(dbs[i],
            "CREATE TABLE Track(id INTEGER PRIMARY KEY, path TEXT, isAnalyzed INTEGER DEFAULT 0, isBeatGridLocked INTEGER DEFAULT 0);"
            "CREATE TABLE PerformanceData(trackId INTEGER PRIMARY KEY, trackData BLOB, overviewWaveFormData BLOB,"
            " beatData BLOB, quickCues BLOB, loops BLOB, thirdPartySourceId INTEGER, activeOnLoadLoops INTEGER);"
            "INSERT INTO Track(id,path) VALUES(1,'" SC_OFFLINE_REL "spotify-4ziPahBp4ihbHFQaoutnRx/Acronym - Hydraulic Fracturing.flac'),"
            "(2,'" SC_OFFLINE_REL "../x.flac'),(3,'" SC_OFFLINE_REL "a/b/c.flac'),(4,'" SC_OFFLINE_REL "a/x' || char(1) || '.flac'),"
            "(5,'" SC_OFFLINE_REL "./a/b/c.flac');"
            "INSERT INTO PerformanceData(trackId) VALUES(1),(2),(3),(4),(5);", NULL, NULL, NULL) == SQLITE_OK);
    }
    assert(!sc_shadow_analysis_fill(api, dbs[1], 1)); // same row, wrong library
    for (int i = 2; i <= 5; i++) assert(!sc_shadow_analysis_fill(api, dbs[0], i));
    assert(sc_shadow_analysis_fill(api, dbs[0], 1));
    assert(!sc_shadow_analysis_fill(api, dbs[0], 1)); // dedup: written once per sidecar digest
    sqlite3_stmt *st;
    assert(sqlite3_prepare_v2(dbs[0], "SELECT CAST(trackData AS TEXT)||CAST(overviewWaveFormData AS TEXT)||CAST(beatData AS TEXT)"
                                      "||CAST(quickCues AS TEXT)||CAST(loops AS TEXT), isAnalyzed FROM PerformanceData JOIN Track ON id=trackId "
                                      "ORDER BY id", -1, &st, NULL) == SQLITE_OK);
    for (int id = 1; id <= 5; id++) {
        assert(sqlite3_step(st) == SQLITE_ROW);
        if (id == 1) assert(!strcmp((const char *)sqlite3_column_text(st, 0), "trackwavesbeatscuesloop") && sqlite3_column_int(st, 1) == 1);
        else assert(sqlite3_column_type(st, 0) == SQLITE_NULL && sqlite3_column_int(st, 1) == 0);
    }
    sqlite3_finalize(st);
    assert(sqlite3_prepare_v2(dbs[1], "SELECT count(*) FROM PerformanceData WHERE trackData IS NOT NULL", -1, &st, NULL) == SQLITE_OK);
    assert(sqlite3_step(st) == SQLITE_ROW && sqlite3_column_int(st, 0) == 0);
    sqlite3_finalize(st);

    // Never regridded: a .perf.regrid.run beside an offline copy does not clear isAnalyzed.
    snprintf(file, sizeof file, "%s/Acronym - Hydraulic Fracturing.flac.perf.regrid.run", album);
    write_file(file, "g2", 2);
    sc_shadow_analysis_fill_ex(api, dbs[0], 1, 1);
    assert(sqlite3_prepare_v2(dbs[0], "SELECT isAnalyzed FROM Track WHERE id=1", -1, &st, NULL) == SQLITE_OK);
    assert(sqlite3_step(st) == SQLITE_ROW && sqlite3_column_int(st, 0) == 1);
    sqlite3_finalize(st);
    // With four-deck copies off, peer paths are not ours; offline ones still are.
    const char *rel;
    sc_shadow_peers_enabled = 0;
    assert(!sc_shadow_copy_root(SC_SHADOW_REL "peer-f012/x.wav", &rel));
    assert(sc_shadow_copy_root(SC_OFFLINE_REL "spotify-x/x.flac", &rel) == sc_offline_root && !strcmp(rel, "spotify-x/x.flac"));
    sc_shadow_peers_enabled = 1;

    assert(sqlite3_close(dbs[0]) == SQLITE_OK && sqlite3_close(dbs[1]) == SQLITE_OK);
    snprintf(file, sizeof file, "rm -rf '%s'", dir);
    assert(!system(file));
}

int main(void) {
    static const unsigned char payload[] = "RBXA1"
        "\5\0\0\0" "track" "\5\0\0\0" "waves" "\5\0\0\0" "beats"
        "\5\0\0\0" "cues!" "\0\0\0\0";
    char dir[] = "/tmp/shadow-analysis-XXXXXX", path[256], stick[256], contents[256], cache[256], sidecar[256], malformed[256];
    assert(mkdtemp(dir));
    sc_shadow_root = dir;
    snprintf(path, sizeof path, "%s/m.db", dir);
    snprintf(stick, sizeof stick, "%s/usb.db", dir);
    snprintf(cache, sizeof cache, "%s/peer-f012", dir);
    snprintf(contents, sizeof contents, "%s/peer-f012/Contents", dir);
    snprintf(sidecar, sizeof sidecar, "%s/peer-f012/Contents/L'ete.wav.analysis", dir);
    snprintf(malformed, sizeof malformed, "%s/peer-f012/corrupt.wav.analysis", dir);
    assert(!mkdir(cache, 0700) && !mkdir(contents, 0700));
    FILE *out = fopen(sidecar, "wb");
    assert(out && fwrite(payload, 1, sizeof payload - 1, out) == sizeof payload - 1 && !fclose(out));
    out = fopen(malformed, "wb");
    assert(out && fwrite(payload, 1, sizeof payload - 2, out) == sizeof payload - 2 && !fclose(out));
    char audio[256];
    snprintf(audio, sizeof audio, "%s/peer-f012/Contents/L'ete.wav", dir);
    assert(sc_shadow_analysis_staged(audio));
    snprintf(audio, sizeof audio, "%s/peer-f012/missing.wav", dir);
    assert(!sc_shadow_analysis_staged(audio));
    snprintf(audio, sizeof audio, "%s/peer-f012/Contents/../corrupt.wav", dir);
    assert(!sc_shadow_analysis_staged(audio));

    sc_shadow_library = path;
    sqlite3 *db = library(path), *usb = library(stick);
    const struct sc_shadow_sqlite api = {exec_sql, filename};
    assert(sc_shadow_analysis_bound(SC_SHADOW_TRACK_READ "t.isAnalyzed FROM Track AS t WHERE t.id = ? ;"));
    assert(!sc_shadow_analysis_bound(SC_SHADOW_TRACK_READ "t.isAnalyzed FROM Track AS t WHERE t.id = ? OR 1"));
    assert(!sc_shadow_analysis_bound(SC_SHADOW_SELECT "?"));
    assert(!sc_shadow_analysis_fill(&api, usb, 1)); // Same ID and path, wrong library.
    for (int i = 2; i <= 5; i++) assert(!sc_shadow_analysis_fill(&api, db, i));
    check_flags(usb, 0);
    check_flags(db, 0);

    sqlite3_stmt *stmt = NULL;
    assert(sqlite3_prepare_v2(db, "SELECT id,isAnalyzed FROM Track WHERE id=?", -1, &stmt, NULL) == SQLITE_OK);
    assert(sqlite3_bind_int64(stmt, 1, 1) == SQLITE_OK);
    assert(sqlite3_exec(db, "BEGIN", NULL, NULL, NULL) == SQLITE_OK);
    assert(sc_shadow_analysis_fill(&api, sqlite3_db_handle(stmt), 1));
    assert(sqlite3_step(stmt) == SQLITE_ROW && sqlite3_column_int(stmt, 1) == 1);
    sqlite3_finalize(stmt);
    check_flags(db, 1);
    assert(!sc_shadow_analysis_fill(&api, db, 1));
    assert(sqlite3_prepare_v2(db, SC_SHADOW_SELECT "?", -1, &stmt, NULL) == SQLITE_OK);
    assert(sqlite3_bind_int64(stmt, 1, 1) == SQLITE_OK);
    assert(sqlite3_step(stmt) == SQLITE_ROW);
    for (int i = 1; i < 5; i++) {
        const char *want[] = {"track", "waves", "beats", "cues!"};
        assert(sqlite3_column_bytes(stmt, i) == 5 && !memcmp(sqlite3_column_blob(stmt, i), want[i - 1], 5));
    }
    assert(sqlite3_column_type(stmt, 5) == SQLITE_NULL);
    sqlite3_finalize(stmt);
    assert(sqlite3_exec(db, "ROLLBACK", NULL, NULL, NULL) == SQLITE_OK);
    check_flags(db, 0);
    assert(sc_shadow_analysis_fill(&api, db, 1)); // The first fill followed Engine's transaction.
    check_flags(db, 1);
    // RIGHT, 2026-11-19: a copy is used again for the same track, and its row still held
    // what an earlier load had left (a grid of another build, an overview never finished),
    // so the shadow lane drew another grid than the source and no overview. The row is the
    // staged analysis again, and is written only when it differs.
    assert(!sc_shadow_analysis_fill(&api, db, 1));
    // RIGHT, 2026-11-26: 0.5-1 s into one copy load Engine saves its own decoder-trimmed
    // trackData and synced quickCues via SC_SHADOW_INSERT and re-reads Track. The hook must
    // fill only once per sidecar digest and must not overwrite Engine's post-load updates.
    assert(sqlite3_exec(db, "UPDATE PerformanceData SET trackData = X'7472696d6d6564', quickCues = X'73796e636564' WHERE trackId = 1", NULL, NULL, NULL) == SQLITE_OK);
    assert(!sc_shadow_analysis_fill(&api, db, 1));
    assert(sqlite3_prepare_v2(db, "SELECT CAST(trackData AS TEXT) || '/' || CAST(quickCues AS TEXT) FROM PerformanceData WHERE trackId = 1", -1, &stmt, NULL) == SQLITE_OK);
    assert(sqlite3_step(stmt) == SQLITE_ROW && !strcmp((const char *)sqlite3_column_text(stmt, 0), "trimmed/synced"));
    sqlite3_finalize(stmt);
    assert(sqlite3_exec(db, "UPDATE PerformanceData SET beatData = X'00', overviewWaveFormData = NULL, thirdPartySourceId = NULL WHERE trackId = 1;"
                            "UPDATE Track SET isAnalyzed = 0 WHERE id = 1", NULL, NULL, NULL) == SQLITE_OK);
    assert(sc_shadow_analysis_fill(&api, db, 1));
    check_flags(db, 1);
    // The source's grid was edited in rekordbox: the newer analysis replaces the copy's.
    static const unsigned char edited[] = "RBXA1"
        "\5\0\0\0" "track" "\5\0\0\0" "waves" "\5\0\0\0" "BEATS"
        "\5\0\0\0" "cues!" "\0\0\0\0";
    out = fopen(sidecar, "wb");
    assert(out && fwrite(edited, 1, sizeof edited - 1, out) == sizeof edited - 1 && !fclose(out));
    assert(sc_shadow_analysis_fill(&api, db, 1) && !sc_shadow_analysis_fill(&api, db, 1));
    assert(sqlite3_prepare_v2(db, "SELECT hex(overviewWaveFormData) || '/' || hex(beatData) FROM PerformanceData WHERE trackId = 1", -1, &stmt, NULL) == SQLITE_OK);
    assert(sqlite3_step(stmt) == SQLITE_ROW && !strcmp((const char *)sqlite3_column_text(stmt, 0), "7761766573/4245415453"));
    sqlite3_finalize(stmt);
    // Neighbours: a track of the library, a copy without a staged analysis, a path out of
    // the cache and a damaged record are left alone, also now that their rows are read.
    assert(sqlite3_exec(db, "UPDATE PerformanceData SET beatData = X'00' WHERE trackId > 1", NULL, NULL, NULL) == SQLITE_OK);
    for (int i = 2; i <= 5; i++) assert(!sc_shadow_analysis_fill(&api, db, i));
    assert(sqlite3_prepare_v2(db, "SELECT count(*) FROM PerformanceData WHERE trackId > 1 AND hex(beatData) = '00'", -1, &stmt, NULL) == SQLITE_OK);
    assert(sqlite3_step(stmt) == SQLITE_ROW && sqlite3_column_int(stmt, 0) == 4);
    sqlite3_finalize(stmt);
    // #346: in-place grid update arms <copy>.perf.regrid -> .perf.regrid.run for
    // peer-* copies only when a valid EXPF v1 <copy>.perf exists, and clears
    // isAnalyzed/isBeatGridLocked so AnalysisQueue replays without reload.
    char regrid[300], regrid_run[300], bad_regrid[300], perf_file[300];
    snprintf(audio, sizeof audio, "%s/peer-f012/Contents/L'ete.wav", dir);
    snprintf(perf_file, sizeof perf_file, "%s.perf", audio);
    snprintf(regrid, sizeof regrid, "%s.perf.regrid", audio);
    snprintf(regrid_run, sizeof regrid_run, "%s.perf.regrid.run", audio);
    snprintf(bad_regrid, sizeof bad_regrid, "%s/peer-f012/../outside.wav", dir);
    assert(!sc_shadow_regrid_arm(audio));
    assert(!sc_shadow_regrid_ready(audio));
    out = fopen(regrid, "wb"); assert(out && fputs("g2", out) >= 0 && !fclose(out));
    // Missing or corrupt .perf must refuse ready & arm (copy keeps old grid).
    assert(!sc_shadow_regrid_ready(audio));
    assert(!sc_shadow_regrid_arm(audio));
    out = fopen(perf_file, "wb"); assert(out && fputs("BAD!", out) >= 0 && !fclose(out));
    assert(!sc_shadow_regrid_ready(audio));
    assert(!sc_shadow_regrid_arm(audio));
    // Write a valid minimal EXPF v1 .perf (track=20B, beats=4B, overview=27B).
    {
        unsigned char expf[16 + 4 + 20 + 4 + 4 + 4 + 27];
        memset(expf, 0, sizeof expf);
        memcpy(expf, "EXPF", 4);
        uint32_t ver = 1, lt = 20, lb = 4, lo = 27;
        double bpm = 128.0;
        memcpy(expf + 4, &ver, 4);
        memcpy(expf + 8, &bpm, 8);
        memcpy(expf + 16, &lt, 4);
        memcpy(expf + 16 + 4 + 20, &lb, 4);
        memcpy(expf + 16 + 4 + 20 + 4, "GRID", 4);
        memcpy(expf + 16 + 4 + 20 + 4 + 4, &lo, 4);
        out = fopen(perf_file, "wb"); assert(out && fwrite(expf, 1, sizeof expf, out) == sizeof expf && !fclose(out));
    }
    assert(sc_shadow_regrid_ready(audio));
    assert(!sc_shadow_regrid_ready(bad_regrid));
    // Native regrid socket datagram parser rejects malformed IDs, NULs, control chars, and non-peer paths.
    char dgram[400], parsed_path[400];
    long long parsed_id = 0;
    snprintf(dgram, sizeof dgram, "42\t%s", audio);
    assert(sc_shadow_regrid_parse(dgram, strlen(dgram), &parsed_id, parsed_path, sizeof parsed_path));
    assert(parsed_id == 42 && !strcmp(parsed_path, audio));
    assert(!sc_shadow_regrid_parse("0\t/tmp/x", 8, &parsed_id, parsed_path, sizeof parsed_path));
    snprintf(dgram, sizeof dgram, "0\t%s", audio);
    assert(!sc_shadow_regrid_parse(dgram, strlen(dgram), &parsed_id, parsed_path, sizeof parsed_path));
    snprintf(dgram, sizeof dgram, "-7\t%s", audio);
    assert(!sc_shadow_regrid_parse(dgram, strlen(dgram), &parsed_id, parsed_path, sizeof parsed_path));
    snprintf(dgram, sizeof dgram, "99999999999999999999999\t%s", audio);
    assert(!sc_shadow_regrid_parse(dgram, strlen(dgram), &parsed_id, parsed_path, sizeof parsed_path));
    snprintf(dgram, sizeof dgram, "42\t%s", bad_regrid);
    assert(!sc_shadow_regrid_parse(dgram, strlen(dgram), &parsed_id, parsed_path, sizeof parsed_path));
    snprintf(dgram, sizeof dgram, "42\t%s\n", audio);
    assert(!sc_shadow_regrid_parse(dgram, strlen(dgram), &parsed_id, parsed_path, sizeof parsed_path));
    snprintf(dgram, sizeof dgram, "42\t%s", audio);
    assert(!sc_shadow_regrid_parse(dgram, strlen(dgram) + 1, &parsed_id, parsed_path, sizeof parsed_path)); // embedded NUL
    assert(!sc_shadow_regrid_arm(bad_regrid));
    assert(sc_shadow_regrid_arm(audio));
    assert(!sc_shadow_regrid_arm(audio)); // one-shot atomic rename
    assert(access(regrid, F_OK) != 0 && access(regrid_run, F_OK) == 0);
    assert(sqlite3_exec(db, "UPDATE Track SET isAnalyzed = 1, isBeatGridLocked = 1 WHERE id = 1", NULL, NULL, NULL) == SQLITE_OK);
    // Normal fill (regrid == 0) leaves isAnalyzed = 1 and isBeatGridLocked = 1 even while .regrid.run exists.
    assert(!sc_shadow_analysis_fill_ex(&api, db, 1, 0));
    assert(sqlite3_prepare_v2(db, "SELECT isAnalyzed,isBeatGridLocked FROM Track WHERE id=1", -1, &stmt, NULL) == SQLITE_OK);
    assert(sqlite3_step(stmt) == SQLITE_ROW && sqlite3_column_int(stmt, 0) == 1 && sqlite3_column_int(stmt, 1) == 1);
    sqlite3_finalize(stmt);
    // If .perf disappears after arming .regrid.run, regrid fill does NOT clear isAnalyzed/isBeatGridLocked.
    assert(!unlink(perf_file));
    assert(!sc_shadow_analysis_fill_ex(&api, db, 1, 1));
    assert(sqlite3_prepare_v2(db, "SELECT isAnalyzed,isBeatGridLocked FROM Track WHERE id=1", -1, &stmt, NULL) == SQLITE_OK);
    assert(sqlite3_step(stmt) == SQLITE_ROW && sqlite3_column_int(stmt, 0) == 1 && sqlite3_column_int(stmt, 1) == 1);
    sqlite3_finalize(stmt);
    // Restore valid .perf: regrid fill (regrid == 1) bypasses sc_shadow_filled
    // even for an unchanged sidecar digest, rewrites PerformanceData, and clears
    // isAnalyzed and isBeatGridLocked for peer-* track 1.
    assert(sqlite3_exec(db, "UPDATE PerformanceData SET beatData = X'7374616c65' WHERE trackId = 1", NULL, NULL, NULL) == SQLITE_OK);
    {
        unsigned char expf[16 + 4 + 20 + 4 + 4 + 4 + 27];
        memset(expf, 0, sizeof expf);
        memcpy(expf, "EXPF", 4);
        uint32_t ver = 1, lt = 20, lb = 4, lo = 27;
        double bpm = 128.0;
        memcpy(expf + 4, &ver, 4);
        memcpy(expf + 8, &bpm, 8);
        memcpy(expf + 16, &lt, 4);
        memcpy(expf + 16 + 4 + 20, &lb, 4);
        memcpy(expf + 16 + 4 + 20 + 4, "GRID", 4);
        memcpy(expf + 16 + 4 + 20 + 4 + 4, &lo, 4);
        out = fopen(perf_file, "wb"); assert(out && fwrite(expf, 1, sizeof expf, out) == sizeof expf && !fclose(out));
    }
    assert(sc_shadow_analysis_fill_ex(&api, db, 1, 1));
    assert(sqlite3_prepare_v2(db, "SELECT hex(beatData) FROM PerformanceData WHERE trackId = 1", -1, &stmt, NULL) == SQLITE_OK);
    assert(sqlite3_step(stmt) == SQLITE_ROW && !strcmp((const char *)sqlite3_column_text(stmt, 0), "4245415453"));
    sqlite3_finalize(stmt);
    check_flags(db, 0);
    // Non-peer tracks are never touched even with regrid == 1.
    assert(sqlite3_exec(db, "UPDATE Track SET isAnalyzed = 1 WHERE id = 2", NULL, NULL, NULL) == SQLITE_OK);
    assert(!sc_shadow_analysis_fill_ex(&api, db, 2, 1));
    check_flags(db, 2);
    assert(!unlink(regrid_run) && !unlink(perf_file));
    assert(sqlite3_close(usb) == SQLITE_OK && sqlite3_close(db) == SQLITE_OK);
    assert(!unlink(path) && !unlink(stick) && !unlink(sidecar) && !unlink(malformed));
    assert(!rmdir(contents) && !rmdir(cache) && !rmdir(dir));
    test_offline_library(&api);
    return 0;
}
