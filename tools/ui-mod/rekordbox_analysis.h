#ifndef SC_REKORDBOX_ANALYSIS_H
#define SC_REKORDBOX_ANALYSIS_H

#include <fcntl.h>
#include <limits.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>
#include "sql_match.h"

// Engine 5.3.0 reads a streamed track's analysis with this statement, the id inline.
#define SC_RBX_ANALYSIS_SELECT "SELECT trackId, trackData, overviewWaveFormData, beatData, quickCues, loops, thirdPartySourceId, activeOnLoadLoops FROM PerformanceData WHERE trackId = "

// The track whose analysis sql reads (n bytes, or NUL-terminated if n < 0), or 0.
static long long sc_rbx_analysis_track(const char *sql, int n) {
    size_t len = sizeof SC_RBX_ANALYSIS_SELECT - 1;
    int rem = n;
    const char *s = sc_sql_skip_ws_and_comments_n(sql, n, &rem);
    if (!s || (rem >= 0 && (size_t)rem <= len) || !sc_sql_istarts_with_n(s, rem, SC_RBX_ANALYSIS_SELECT, len))
        return 0;
    const char *p = s + len, *end = rem >= 0 ? s + rem : NULL;
    long long id = 0;
    while ((!end || p < end) && *p >= '0' && *p <= '9') {
        if (id > 100000000000LL) return 0;
        id = id * 10 + (*p++ - '0');
    }
    if (p == s + len) return 0;
    return sc_sql_only_trailing_ws_semi_comments_n(p, end) ? id : 0;
}

// Whether sql is Engine's read of a track's analysis with the id bound ("… = ?"): Engine
// builds it with a placeholder and binds the id at each read (morning test 2026-11-17:
// twelve reads of the loaded row, and not one with the id in the prepared text).
static int sc_rbx_analysis_bound(const char *sql) {
    size_t len = sizeof SC_RBX_ANALYSIS_SELECT - 1;
    const char *s = sc_sql_skip_ws_and_comments(sql);
    if (!s || !sc_sql_istarts_with_n(s, -1, SC_RBX_ANALYSIS_SELECT, len) || s[len] != '?') return 0;
    return sc_sql_only_trailing_ws_semi_comments(s + len + 1);
}

// The streaming service's track id that ends Engine's uri ("…/855"), or 0.
static long long sc_rbx_uri_id(const char *uri) {
    size_t n = uri ? strlen(uri) : 0, i = n;
    while (i > 0 && uri[i - 1] >= '0' && uri[i - 1] <= '9') i--;
    if (i == n || n - i > 12 || i == 0 || (uri[i - 1] != '/' && uri[i - 1] != ':')) return 0;
    return strtoll(uri + i, NULL, 10);
}

// The UPDATE that gives the empty PerformanceData row of track the analysis in b, the file
// stream-sync writes: "RBXA1", then trackData, overviewWaveFormData, beatData, quickCues
// and loops, each a little-endian uint32 length and its bytes, then the
// encoder's analysed flag (omitted by older builds). NULL if b is not one.
// again: the row holds an older fill (see sc_rbx_fill); all of it is replaced and the
// import mark that fill wrote goes.
static char *sc_rbx_analysis_sql(const unsigned char *b, size_t n, long long track, int again) {
    static const char *const columns[] = {"trackData", "overviewWaveFormData", "beatData", "quickCues", "loops"};
    size_t at = 5, len[5], start[5], total = 256;
    if (n < 5 || memcmp(b, "RBXA1", 5)) return NULL;
    for (int i = 0; i < 5; i++) {
        if (n - at < 4) return NULL;
        len[i] = (size_t)b[at] | (size_t)b[at + 1] << 8 | (size_t)b[at + 2] << 16 | (size_t)b[at + 3] << 24;
        start[i] = at + 4;
        if (len[i] > n - start[i]) return NULL;
        at = start[i] + len[i];
        total += strlen(columns[i]) + 8 + 2 * len[i];
    }
    int analysed = 1;
    if (n - at == 1 && b[at] <= 1) analysed = b[at++];
    if (at != n || !len[0] || !len[2]) return NULL;
    char *sql = malloc(total), *p = sql;
    if (!sql) return NULL;
    p += sprintf(p, "UPDATE PerformanceData SET ");
    for (int i = 0; i < 5; i++) {
        p += sprintf(p, "%s%s = ", i ? ", " : "", columns[i]);
        if (!len[i]) { p += sprintf(p, "NULL"); continue; }
        *p++ = 'X'; *p++ = '\'';
        for (size_t k = 0; k < len[i]; k++) p += sprintf(p, "%02x", b[start[i] + k]);
        *p++ = '\'';
    }
    // No import mark (thirdPartySourceId): Engine shifts a marked row's grid, cues and
    // loops by its own rekordbox correction when it loads the audio (an MP3 by 2292
    // samples), and ours is in the data already. Leave the user's beat-grid lock as
    // Engine created it.
    sprintf(p, "%s WHERE trackId = %lld%s; UPDATE Track SET isAnalyzed = %d WHERE id = %lld AND changes() > 0",
            again ? ", thirdPartySourceId = NULL" : "", track, again ? "" : " AND trackData IS NULL", analysed, track);
    return sql;
}

// Where stream-sync leaves a Pro DJ Link track's analysis, and ".loading", touched when a
// deck asks it for such a track. Variables for the tests.
static const char *sc_rbx_dir = "/run/enginex-rbx-analysis-v3";
static const char *sc_rbx_drives = "/media/";
static const long sc_rbx_window = 120; // seconds a load request opens the hook for
// Touched by the gateway when it stages <id>.cover for any streamed load (not only Pro DJ Link).
#define SC_RBX_COVER_LOADING ".cover-loading"

static int sc_rbx_window_open(const char *marker) {
    char path[160];
    struct stat st;
    snprintf(path, sizeof path, "%s/%s", sc_rbx_dir, marker);
    return !stat(path, &st) && time(NULL) - st.st_mtime <= sc_rbx_window;
}
#define SC_RBX_DOWNLOADS "/data/downloads/TIDAL/"
#define SC_RBX_DOWNLOADS_REL "../../../../downloads/TIDAL/"

// Engine uses the same 40 hex digits for the temporary and finished downloads.
static const char *sc_rbx_download_key(const char *path, const char *prefix) {
    const size_t n = strlen(prefix);
    if (!path || strncmp(path, prefix, n)) return NULL;
    const char *key = path + n;
    if (strspn(key, "0123456789abcdef") != 40) return NULL;
    const char *ext = key + 40;
    return !strcmp(ext, ".temp") || !strcmp(ext, ".flac") || !strcmp(ext, ".mp3") || !strcmp(ext, ".wav") ||
           !strcmp(ext, ".aif") || !strcmp(ext, ".aiff") || !strcmp(ext, ".aifc") ||
           !strcmp(ext, ".m4a") || !strcmp(ext, ".aac") || !strcmp(ext, ".mp4") ? key : NULL;
}

static int sc_rbx_replay_path(const char *path, char *perf, size_t cap) {
    const char *key = sc_rbx_download_key(path, SC_RBX_DOWNLOADS);
    if (!key) return 0;
    int n = snprintf(perf, cap, "%s/%.40s.perf", sc_rbx_dir, key);
    return n > 0 && (size_t)n < cap && !access(perf, R_OK);
}

// A named Engine temporary copy can still identify an import when no download
// alias was installed. The small index is written by stream-sync before load.
static inline int sc_rbx_replay_named(const char *path, const char *prefix, char *perf, size_t cap) {
    size_t prefix_len = strlen(prefix);
    if (strncmp(path, prefix, prefix_len) || strchr(path + prefix_len, '/')) return 0;
    const char *name = strchr(path + prefix_len, '_');
    struct stat audio, entry;
    if (!name || !*++name || !strcmp(name, ".") || !strcmp(name, "..") ||
        stat(path, &audio) || !S_ISREG(audio.st_mode) || audio.st_size <= 0) return 0;
    char key[512];
    int n = snprintf(key, sizeof key, "%s/names/%lld/%s", sc_rbx_dir, (long long)audio.st_size, name);
    if (n < 0 || (size_t)n >= sizeof key) return 0;
    int fd = open(key, O_RDONLY | O_CLOEXEC | O_NOFOLLOW | O_NONBLOCK);
    if (fd < 0) return 0;
    char id[14];
    ssize_t bytes = !fstat(fd, &entry) && S_ISREG(entry.st_mode) && time(NULL) - entry.st_mtime <= sc_rbx_window
        ? read(fd, id, sizeof id) : -1;
    close(fd);
    if (bytes < 2 || bytes >= (ssize_t)sizeof id || id[bytes - 1] != '\n' || id[0] == '0') return 0;
    id[bytes - 1] = '\0';
    if (strspn(id, "0123456789") != (size_t)bytes - 1) return 0;
    n = snprintf(perf, cap, "%s/%s.bin.perf", sc_rbx_dir, id);
    return n > 0 && (size_t)n < cap && !access(perf, R_OK);
}

static void sc_rbx_link_replay(const char *key, const char *payload) {
    if (!key) return;
    char source[192], target[160];
    snprintf(source, sizeof source, "%s.perf", payload);
    snprintf(target, sizeof target, "%s/%.40s.perf", sc_rbx_dir, key);
    // The same download key always denotes the same Engine streaming track.
    (void)link(source, target);
}

struct sc_rbx_sqlite {
    int (*exec)(void *, const char *, int (*)(void *, int, char **, char **), void *, char **);
    const char *(*filename)(void *, const char *);
    int (*db_readonly)(void *, const char *);
};

struct sc_rbx_row {
    char uri[256];
    char download[41];
    int ours, imported, streaming;
    int marked; // carries the import mark
};

// Engine can rewrite the Track presentation fields after the first streamed load.
// Keep the source identity we already proved for this library row so a later
// PerformanceData read can still refresh a newer .bin through Engine's connection.
#define SC_RBX_TRACK_MAP_CAP 256
struct sc_rbx_track_map {
    long long track;
    long long id;
    char download[41];
    unsigned long long age;
};
static struct sc_rbx_track_map sc_rbx_track_maps[SC_RBX_TRACK_MAP_CAP];
static unsigned sc_rbx_track_map_next;
static unsigned long long sc_rbx_track_map_clock;
static int sc_rbx_track_map_loaded;
static pthread_mutex_t sc_rbx_track_map_mu = PTHREAD_MUTEX_INITIALIZER;

static void sc_rbx_track_map_path(char path[PATH_MAX]) {
    snprintf(path, PATH_MAX, "%s/rowmap", sc_rbx_dir);
}

static int sc_rbx_write_all(int fd, const char *data, size_t size) {
    size_t at = 0;
    while (at < size) {
        ssize_t wrote = write(fd, data + at, size - at);
        if (wrote <= 0) return 0;
        at += (size_t)wrote;
    }
    return 1;
}

// Called with sc_rbx_track_map_mu held. The map is short-lived (/run), so a
// complete replacement keeps it bounded even after hundreds of track loads.
static void sc_rbx_compact_track_map_locked(void) {
    char path[PATH_MAX], temp[PATH_MAX], line[128];
    unsigned order[SC_RBX_TRACK_MAP_CAP];
    for (unsigned i = 0; i < sc_rbx_track_map_next; ++i) {
        order[i] = i;
        for (unsigned j = i; j && sc_rbx_track_maps[order[j]].age < sc_rbx_track_maps[order[j - 1]].age; --j) {
            unsigned swap = order[j];
            order[j] = order[j - 1];
            order[j - 1] = swap;
        }
    }
    sc_rbx_track_map_path(path);
    int n = snprintf(temp, sizeof temp, "%s.tmp", path);
    if (n <= 0 || (size_t)n >= sizeof temp) return;
    int fd = open(temp, O_WRONLY | O_CREAT | O_TRUNC | O_CLOEXEC | O_NOFOLLOW, 0600);
    if (fd < 0) return;
    int ok = 1;
    for (unsigned i = 0; i < sc_rbx_track_map_next && ok; ++i) {
        const struct sc_rbx_track_map *slot = &sc_rbx_track_maps[order[i]];
        n = snprintf(line, sizeof line, "%lld %lld%s%s\n", slot->track, slot->id,
                     slot->download[0] ? " " : "", slot->download);
        ok = n > 0 && (size_t)n < sizeof line && sc_rbx_write_all(fd, line, (size_t)n);
    }
    if (close(fd) || !ok || rename(temp, path)) unlink(temp);
}

static const char *sc_rbx_map_space(const char *p) {
    while (*p == ' ' || *p == '\t') p++;
    return p;
}

static int sc_rbx_parse_track_map(const char *line, long long *track, long long *id, char download[41]) {
    char *end;
    const char *p = sc_rbx_map_space(line);
    long long parsed_track = strtoll(p, &end, 10);
    if (end == p || parsed_track <= 0) return 0;
    p = sc_rbx_map_space(end);
    long long parsed_id = strtoll(p, &end, 10);
    if (end == p || parsed_id <= 0) return 0;
    p = sc_rbx_map_space(end);
    download[0] = 0;
    if (*p == 0 || *p == '\n') goto done;
    size_t n = 0;
    while ((p[n] >= '0' && p[n] <= '9') || (p[n] >= 'a' && p[n] <= 'f')) n++;
    if (n != 40) return 0;
    memcpy(download, p, n);
    download[n] = 0;
    p = sc_rbx_map_space(p + n);
    if (*p != 0 && *p != '\n') return 0;
done:
    *track = parsed_track;
    *id = parsed_id;
    return 1;
}

static void sc_rbx_load_track_map(void) {
    pthread_mutex_lock(&sc_rbx_track_map_mu);
    if (sc_rbx_track_map_loaded) { pthread_mutex_unlock(&sc_rbx_track_map_mu); return; }
    sc_rbx_track_map_loaded = 1;
    char path[PATH_MAX], line[128], download[41];
    sc_rbx_track_map_path(path);
    int fd = open(path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
    if (fd < 0) { pthread_mutex_unlock(&sc_rbx_track_map_mu); return; }
    FILE *file = fdopen(fd, "r");
    if (!file) { close(fd); pthread_mutex_unlock(&sc_rbx_track_map_mu); return; }
    while (sc_rbx_track_map_next < SC_RBX_TRACK_MAP_CAP && fgets(line, sizeof line, file)) {
        long long track = 0, id = 0;
        download[0] = 0;
        if (!sc_rbx_parse_track_map(line, &track, &id, download)) continue;
        int duplicate = 0;
        for (unsigned i = 0; i < sc_rbx_track_map_next; ++i)
            if (sc_rbx_track_maps[i].track == track) { duplicate = 1; break; }
        if (duplicate) continue;
        struct sc_rbx_track_map *slot = &sc_rbx_track_maps[sc_rbx_track_map_next++];
        slot->track = track;
        slot->id = id;
        slot->age = ++sc_rbx_track_map_clock;
        snprintf(slot->download, sizeof slot->download, "%s", download);
    }
    fclose(file);
    pthread_mutex_unlock(&sc_rbx_track_map_mu);
}

static void sc_rbx_remember_track(long long track, long long id, const char *download) {
    if (track <= 0 || id <= 0) return;
    pthread_mutex_lock(&sc_rbx_track_map_mu);
    for (unsigned i = 0; i < SC_RBX_TRACK_MAP_CAP; ++i) {
        if (sc_rbx_track_maps[i].track == track) {
            sc_rbx_track_maps[i].id = id;
            snprintf(sc_rbx_track_maps[i].download, sizeof sc_rbx_track_maps[i].download, "%s", download ? download : "");
            sc_rbx_track_maps[i].age = ++sc_rbx_track_map_clock;
            sc_rbx_compact_track_map_locked();
            pthread_mutex_unlock(&sc_rbx_track_map_mu);
            return;
        }
    }
    unsigned slot_index = sc_rbx_track_map_next;
    if (slot_index < SC_RBX_TRACK_MAP_CAP) {
        sc_rbx_track_map_next++;
    } else {
        slot_index = 0;
        for (unsigned i = 1; i < SC_RBX_TRACK_MAP_CAP; ++i)
            if (sc_rbx_track_maps[i].age < sc_rbx_track_maps[slot_index].age) slot_index = i;
    }
    struct sc_rbx_track_map *slot = &sc_rbx_track_maps[slot_index];
    slot->track = track;
    slot->id = id;
    snprintf(slot->download, sizeof slot->download, "%s", download ? download : "");
    slot->age = ++sc_rbx_track_map_clock;
    sc_rbx_compact_track_map_locked();
    pthread_mutex_unlock(&sc_rbx_track_map_mu);
}

static int sc_rbx_lookup_track(long long track, long long *id, char download[41]) {
    if (track <= 0) return 0;
    pthread_mutex_lock(&sc_rbx_track_map_mu);
    for (unsigned i = 0; i < SC_RBX_TRACK_MAP_CAP; ++i) {
        if (sc_rbx_track_maps[i].track != track) continue;
        if (id) *id = sc_rbx_track_maps[i].id;
        if (download) snprintf(download, 41, "%s", sc_rbx_track_maps[i].download);
        sc_rbx_track_maps[i].age = ++sc_rbx_track_map_clock;
        pthread_mutex_unlock(&sc_rbx_track_map_mu);
        return 1;
    }
    pthread_mutex_unlock(&sc_rbx_track_map_mu);
    return 0;
}

static int sc_rbx_row(void *arg, int n, char **value, char **name) {
    struct sc_rbx_row *row = arg;
    (void)name;
    // SQLite's NULL mark is represented as -1 only for a row whose identity still
    // matches our gateway; it is eligible for history-guarded refresh, not first fill.
    row->imported = n >= 4 && value[3] && (!strcmp(value[3], "1") || !strcmp(value[3], "-1"));
    row->marked = row->imported && value[3][0] == '1';
    // A streaming row is safe to identify by its URI; the rekordbox analysis path
    // additionally requires the label prefix below.
    // The download's key names the file whatever Engine has made of the uri since.
    const char *key = n >= 3 ? sc_rbx_download_key(value[2], SC_RBX_DOWNLOADS_REL) : NULL;
    if (key) snprintf(row->download, sizeof row->download, "%.40s", key);
    if (n >= 3 && value[0] && !strncmp(value[0], "streaming://TIDAL/Track/", 24)) {
        snprintf(row->uri, sizeof row->uri, "%s", value[0]);
        row->streaming = 1;
        if (value[1] && !strncmp(value[1], "rekordbox [", 11)) row->ours = 1;
    }
    return 0;
}

static int sc_rbx_verbose; // with the trace flag: say why a read was left alone
static const char *sc_rbx_history = "/data/enginex/rekordbox-imports";

static unsigned char *sc_rbx_read(const char *path, size_t *n) {
    int fd = open(path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
    if (fd < 0) return NULL;
    struct stat st;
    unsigned char *b = NULL;
    if (!fstat(fd, &st) && S_ISREG(st.st_mode) && st.st_size >= 0 && st.st_size < (8 << 20)) {
        *n = (size_t)st.st_size;
        b = malloc(*n + 1);
        if (b && read(fd, b, *n) != (ssize_t)*n) { free(b); b = NULL; }
    }
    close(fd);
    return b;
}

struct sc_rbx_blob { const unsigned char *b; size_t n; };

static int sc_rbx_edits(const unsigned char *b, size_t n, struct sc_rbx_blob edits[2]) {
    if (!b || n < 5 || memcmp(b, "RBXA1", 5)) return 0;
    size_t at = 5;
    for (int i = 0; i < 5; ++i) {
        if (n - at < 4) return 0;
        size_t len = (size_t)b[at] | (size_t)b[at + 1] << 8 | (size_t)b[at + 2] << 16 | (size_t)b[at + 3] << 24;
        at += 4;
        if (len > n - at || ((i == 0 || i == 2) && !len)) return 0;
        if (i == 2 || i == 3) edits[i - 2] = (struct sc_rbx_blob){b + at, len};
        at += len;
    }
    return at == n || (n - at == 1 && b[at] <= 1);
}

static void sc_rbx_edit_path(char *path, size_t cap, long long id, long long track, const char *col) {
    snprintf(path, cap, "%s/%lld-%lld-%s", sc_rbx_history, id, track, col);
}

static void sc_rbx_save_edit(const char *path, struct sc_rbx_blob blob) {
    if (mkdir(sc_rbx_history, 0755) && access(sc_rbx_history, W_OK)) return;
    char tmp[180];
    if (snprintf(tmp, sizeof tmp, "%s.XXXXXX", path) >= (int)sizeof tmp) return;
    int fd = mkstemp(tmp);
    if (fd < 0) return;
    ssize_t written = write(fd, blob.b, blob.n);
    if (close(fd) || written != (ssize_t)blob.n || rename(tmp, path)) unlink(tmp);
}

static char *sc_rbx_blob_sql(char *p, struct sc_rbx_blob blob) {
    if (!blob.n) return p + sprintf(p, "NULL");
    *p++ = 'X'; *p++ = '\'';
    for (size_t i = 0; i < blob.n; i++) p += sprintf(p, "%02x", blob.b[i]);
    *p++ = '\'';
    return p;
}

static int sc_rbx_changes(void *arg, int n, char **v, char **names) {
    (void)names;
    if (n == 1 && v[0]) *(int *)arg = !strcmp(v[0], "1");
    return 0;
}

#define SC_RBX_COVER_MAGIC "RBXC1"
#define SC_RBX_COVER_HEADER 25
#define SC_RBX_COVER_MAX (480u << 10)

struct sc_rbx_cover_state {
    int rows;
    int has_picture;
};

static int sc_rbx_cover_state_row(void *arg, int n, char **v, char **names) {
    struct sc_rbx_cover_state *state = arg;
    (void)names;
    if (n == 1) {
        state->rows++;
        state->has_picture = v[0] && v[0][0] == '1';
    }
    return 0;
}

// Apply a staged cover on Engine's own connection. The sidecar is retained when
// no matching empty AlbumArt row exists so a later bind can consume it.
static int sc_rbx_apply_cover(const struct sc_rbx_sqlite *q, void *db, long long track, long long id) {
    if (id <= 0) return 0;
    char path[160];
    snprintf(path, sizeof path, "%s/%lld.cover", sc_rbx_dir, id);
    if (access(path, R_OK)) return 0;
    char state_query[256];
    struct sc_rbx_cover_state state = {0, 0};
    snprintf(state_query, sizeof state_query,
             "SELECT albumArt IS NOT NULL FROM AlbumArt WHERE id = (SELECT albumArtId FROM Track WHERE id = %lld)", track);
    if (q->exec(db, state_query, sc_rbx_cover_state_row, &state, NULL)) return -1;
    if (state.rows && state.has_picture) {
        unlink(path);
        return 0;
    }
    size_t n = 0;
    unsigned char *b = sc_rbx_read(path, &n);
    if (!b) return 0;
    if (n < SC_RBX_COVER_HEADER + 2 || n > SC_RBX_COVER_HEADER + SC_RBX_COVER_MAX ||
        memcmp(b, SC_RBX_COVER_MAGIC, 5) || b[SC_RBX_COVER_HEADER] != 0xff || b[SC_RBX_COVER_HEADER + 1] != 0xd8) {
        if (n > SC_RBX_COVER_HEADER + SC_RBX_COVER_MAX) unlink(path);
        free(b);
        return 0;
    }
    size_t hex = 2 * (n - 5);
    char *sql = malloc(256 + hex);
    if (!sql) { free(b); return -1; }
    char *p = sql + sprintf(sql, "UPDATE AlbumArt SET hash = X'");
    for (size_t i = 5; i < 25; i++) p += sprintf(p, "%02x", b[i]);
    p += sprintf(p, "', albumArt = X'");
    for (size_t i = SC_RBX_COVER_HEADER; i < n; i++) p += sprintf(p, "%02x", b[i]);
    p += sprintf(p, "' WHERE albumArt IS NULL AND id = (SELECT albumArtId FROM Track WHERE id = %lld); SELECT changes()", track);
    int changed = 0;
    int err = q->exec(db, sql, sc_rbx_changes, &changed, NULL);
    free(sql);
    free(b);
    if (!err && changed) unlink(path);
    return err ? -1 : changed;
}

// The streaming id of track's Track row, read without PerformanceData, or 0.
static long long sc_rbx_track_cover_id(const struct sc_rbx_sqlite *q, void *db, long long track) {
    char query[96];
    struct sc_rbx_row row = {.ours = 0};
    snprintf(query, sizeof query, "SELECT uri,label,path FROM Track WHERE id=%lld", track);
    return !q->exec(db, query, sc_rbx_row, &row, NULL) && row.streaming ? sc_rbx_uri_id(row.uri) : 0;
}

// Engine 5.4.0 reads the jog-wheel cover with this bound statement (in its strings), before
// and apart from the PerformanceData read.
#define SC_RBX_ALBUM_ART_SIZE "SELECT GET_ALBUM_ART_SIZE(hash) FROM AlbumArt WHERE id = ?"

static int sc_rbx_album_art_bound(const char *sql) {
    const char *s = sc_sql_skip_ws_and_comments(sql);
    size_t len = sizeof SC_RBX_ALBUM_ART_SIZE - 1;
    return s && sc_sql_istarts_with_n(s, -1, SC_RBX_ALBUM_ART_SIZE, len) && sc_sql_only_trailing_ws_semi_comments(s + len);
}

struct sc_rbx_art_hit { long long track, id; };

static int sc_rbx_art_row(void *arg, int n, char **v, char **names) {
    struct sc_rbx_art_hit *hit = arg;
    (void)names;
    if (n == 2 && v[0] && v[1] && !strncmp(v[1], "streaming://TIDAL/Track/", 24)) {
        hit->track = strtoll(v[0], NULL, 10);
        hit->id = sc_rbx_uri_id(v[1]);
    }
    return 0;
}

// Before Engine reads AlbumArt row id: when a streamed track still points at the empty
// placeholder and its staged cover is waiting, write it on Engine's connection first.
// Outside a load window, or on a drive's database, not even a read is added.
static int sc_rbx_fill_album_art(const struct sc_rbx_sqlite *q, void *db, long long album_art_id) {
    if (album_art_id <= 0 || (!sc_rbx_window_open(SC_RBX_COVER_LOADING) && !sc_rbx_window_open(".loading"))) return 0;
    const char *main = q->filename(db, "main");
    if (main && !strncmp(main, sc_rbx_drives, strlen(sc_rbx_drives))) return 0;
    char query[320];
    struct sc_rbx_art_hit hit = {0, 0};
    snprintf(query, sizeof query,
             "SELECT t.id,t.uri FROM Track t JOIN AlbumArt a ON a.id = t.albumArtId "
             "WHERE a.id = %lld AND a.albumArt IS NULL AND t.uri LIKE 'streaming://TIDAL/Track/%%' ORDER BY t.id DESC LIMIT 1",
             album_art_id);
    if (q->exec(db, query, sc_rbx_art_row, &hit, NULL) || hit.track <= 0 || hit.id <= 0) return 0;
    return sc_rbx_apply_cover(q, db, hit.track, hit.id);
}

// The comparisons are part of the UPDATE on Engine's own connection. A
// changed cue never prevents an untouched grid from receiving a source edit.
static int sc_rbx_update_edit(const struct sc_rbx_sqlite *q, void *db, long long track,
                              const char *col, struct sc_rbx_blob before, struct sc_rbx_blob after) {
    char *sql = malloc(256 + 2 * (before.n + after.n));
    if (!sql) return -1;
    char *p = sql + sprintf(sql, "UPDATE PerformanceData SET %s = ", col);
    p = sc_rbx_blob_sql(p, after);
    p += sprintf(p, " WHERE trackId = %lld AND (thirdPartySourceId = 1 OR thirdPartySourceId IS NULL) AND %s IS ", track, col);
    p = sc_rbx_blob_sql(p, before);
    strcpy(p, "; SELECT changes()");
    int changed = 0;
    int err = q->exec(db, sql, sc_rbx_changes, &changed, NULL);
    free(sql);
    return err ? -1 : changed;
}

static const char *sc_rbx_refresh_edits(const struct sc_rbx_sqlite *q, void *db, const char *payload,
                                        long long track, long long id, const unsigned char *b, size_t n, int first) {
    struct sc_rbx_blob current[2], legacy[2];
    if (!sc_rbx_edits(b, n, current)) return "unreadable";
    char path[192];
    snprintf(path, sizeof path, "%s.previous", payload);
    size_t old_n = 0;
    unsigned char *previous = first ? NULL : sc_rbx_read(path, &old_n);
    int has_legacy = sc_rbx_edits(previous, old_n, legacy);
    int changed = 0, conflict = 0;
    for (int i = 0; i < 2; i++) {
        const char *col = i ? "quickCues" : "beatData";
        sc_rbx_edit_path(path, sizeof path, id, track, col);
        if (first) {
            sc_rbx_save_edit(path, current[i]);
            continue;
        }
        size_t len = 0;
        unsigned char *saved = sc_rbx_read(path, &len);
        if (!saved && !has_legacy) continue; // No known import to compare against.
        struct sc_rbx_blob old = saved ? (struct sc_rbx_blob){saved, len} : legacy[i];
        if (old.n != current[i].n || memcmp(old.b, current[i].b, old.n)) {
            int rc = sc_rbx_update_edit(q, db, track, col, old, current[i]);
            if (rc == 1) {
                sc_rbx_save_edit(path, current[i]);
                changed = 1;
            } else if (!rc) {
                conflict = 1;
            }
        }
        free(saved);
    }
    free(previous);
    if (conflict) return changed ? "refreshed; kept deck edits" : "kept deck edits";
    return changed ? "refreshed" : NULL;
}

// Trace only: what a row looked like when the hook left it alone, and whether the row map
// knows it. One more read, nothing written; the map's ages are not touched.
struct sc_rbx_trace { long long track; int rows; };

static int sc_rbx_trace_row(void *arg, int n, char **v, char **name) {
    struct sc_rbx_trace *t = arg;
    (void)name;
    if (n != 6) return 0;
    t->rows++;
    const char *key = sc_rbx_download_key(v[2], SC_RBX_DOWNLOADS_REL), *map = "none";
    long long id = 0;
    pthread_mutex_lock(&sc_rbx_track_map_mu);
    for (unsigned i = 0; i < SC_RBX_TRACK_MAP_CAP; ++i) {
        const struct sc_rbx_track_map *slot = &sc_rbx_track_maps[i];
        if (slot->track != t->track) continue;
        id = slot->id;
        map = !slot->download[0] ? "no key" : key && !strncmp(key, slot->download, 40) ? "same key" : "other key";
        break;
    }
    pthread_mutex_unlock(&sc_rbx_track_map_mu);
    fprintf(stderr, "engine-ui-hook: rekordbox analysis for track %lld: row uri=%.12s label=%.11s analysed=%s data=%s mark=%s download=%s map=%s (%lld)\n",
            t->track, v[0] ? v[0] : "null", v[1] ? v[1] : "null", v[3] ? v[3] : "null", v[4] && v[4][0] == '1' ? "null" : "set",
            v[5] ? v[5] : "null", key ? "yes" : "no", map, id);
    return 0;
}

static void sc_rbx_trace_skip(const struct sc_rbx_sqlite *q, void *db, long long track) {
    char query[256];
    struct sc_rbx_trace t = {track, 0};
    snprintf(query, sizeof query, "SELECT t.uri,t.label,t.path,t.isAnalyzed,p.trackData IS NULL,p.thirdPartySourceId FROM Track t LEFT JOIN PerformanceData p ON p.trackId=t.id WHERE t.id=%lld", track);
    if (q->exec(db, query, sc_rbx_trace_row, &t, NULL) || !t.rows)
        fprintf(stderr, "engine-ui-hook: rekordbox analysis for track %lld: no Track row\n", track);
}

// Before Engine reads track's analysis on db: when the track is a Pro DJ Link track a deck
// just asked stream-sync for, and its row is empty, fill the row from the file stream-sync
// left. Anything else is Engine's own business: with no load request in the window, or on a
// drive's database, not even a read is added. Returns what it did, or NULL when it did
// nothing; *id says the streaming id.
static const char *sc_rbx_fill_track(const struct sc_rbx_sqlite *q, void *db, long long track, long long *id) {
    char path[160], query[512];
    char mapped_download[41] = "";
    if (track <= 0) return NULL;
    const int have_loading = sc_rbx_window_open(".loading");
    const int have_cover = sc_rbx_window_open(SC_RBX_COVER_LOADING);
    if (!have_loading && !have_cover) return NULL;
    // Engine's own connection has its library attached to a main database without a file.
    const char *main = q->filename(db, "main");
    if (main && !strncmp(main, sc_rbx_drives, strlen(sc_rbx_drives))) return sc_rbx_verbose ? "skipped (a drive's database)" : NULL;
    struct sc_rbx_row row = {.ours = 0};
    if (have_loading) {
        snprintf(query, sizeof query, "SELECT t.uri,t.label,t.path,CASE WHEN p.trackData IS NOT NULL THEN coalesce(p.thirdPartySourceId,-1) END FROM Track t JOIN PerformanceData p ON p.trackId=t.id WHERE t.id=%lld AND (p.trackData IS NULL OR p.thirdPartySourceId=1 OR p.thirdPartySourceId IS NULL)", track);
        if (q->exec(db, query, sc_rbx_row, &row, NULL)) return sc_rbx_verbose ? "skipped (not a rekordbox row)" : NULL;
    }
    long long cover_id = row.streaming ? sc_rbx_uri_id(row.uri) : 0;
    // A regular streamed track (no Pro DJ Link .loading) or one whose row Engine already
    // analysed: its cover comes from the Track row alone.
    if (!cover_id && have_cover) cover_id = sc_rbx_track_cover_id(q, db, track);
    if (cover_id) sc_rbx_apply_cover(q, db, track, cover_id);
    if (!have_loading) return NULL;
    if (row.ours) {
        *id = cover_id;
        sc_rbx_remember_track(track, *id, row.download);
    } else if (!row.streaming && row.imported &&
               sc_rbx_lookup_track(track, id, mapped_download) && row.download[0] &&
               mapped_download[0] && !strcmp(row.download, mapped_download)) {
        // Engine has retained our imported row but no longer exposes the original
        // gateway URI/label in this reload snapshot. The row's download key must
        // still match the remembered source; reused ids in another library stay
        // untouched even when their bytes happen to match our history.
    } else {
        if (sc_rbx_verbose) sc_rbx_trace_skip(q, db, track);
        return sc_rbx_verbose ? "skipped (not a rekordbox row)" : NULL;
    }
    snprintf(path, sizeof path, "%s/%lld.bin", sc_rbx_dir, *id);
    size_t size = 0;
    unsigned char *b = *id ? sc_rbx_read(path, &size) : NULL;
    if (!b) return "no analysis yet";
    const char *result;
    // A fill of before the import mark was dropped (2026-11-19). While the row still has
    // the mark, Engine has not loaded it and would shift it at its next load: all of it is
    // ours. Without the mark Engine has loaded it, and an MP3's grid, cues and loops were
    // shifted and saved then, which looks like an edit on the deck. The row does not say
    // its format until the download is over (path .temp, no fileType), so any row whose
    // fill left no record of the new kind is filled again once.
    char filled[192], imported[192];
    sc_rbx_edit_path(filled, sizeof filled, *id, track, "unmarked");
    sc_rbx_edit_path(imported, sizeof imported, *id, track, "beatData");
    int again = row.ours && row.imported && (row.marked || (access(filled, F_OK) && !access(imported, F_OK)));
    if (row.imported && !again) {
        result = sc_rbx_refresh_edits(q, db, path, track, *id, b, size, 0);
    } else {
        char *update = sc_rbx_analysis_sql(b, size, track, again);
        result = "unreadable";
        if (update) {
            int error = q->exec(db, update, NULL, NULL, NULL);
            result = error ? "update failed" : again ? "filled again" : "filled";
            if (!error) {
                sc_rbx_refresh_edits(q, db, path, track, *id, b, size, 1);
                sc_rbx_save_edit(filled, (struct sc_rbx_blob){(const unsigned char *)"1", 1});
                if (row.download[0]) sc_rbx_link_replay(row.download, path);
            }
        }
        free(update);
    }
    free(b);
    return result;
}

// Before Engine prepares sql on db: the same, when the id is in the text.
static const char *sc_rbx_fill(const struct sc_rbx_sqlite *q, void *db, const char *sql, int n, long long *track, long long *id) {
    if (!(*track = sc_rbx_analysis_track(sql, n))) return NULL;
    return sc_rbx_fill_track(q, db, *track, id);
}

#endif
