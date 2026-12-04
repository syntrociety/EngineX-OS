/* Engine's own Stems row at the top of each of the rekordbox Three Folders (r2, maintainer's decision
 * 2026-11-30: keep the root row and repeat it inside Merged Library, Device Library and OneLibrary).
 *
 * Engine shows a drive's Stems list as one sidebar row at the drive's root: a DatabaseModelItem the
 * playlist-structure builder makes with the type role (11) = 5 (ListsModel.Stemslist), title role (2)
 * "Stems" and name role (0) "®©Stems©®". The stock QML keys everything that row does on the type: it
 * opens the drive's Stems list, takes dropped tracks and lists into the render queue, shows the Stems
 * icon and its animation while renders are queued, and offers no rename, remove or drag.
 *
 * rb-bridge writes one empty playlist named SFR_MARKER ("Stems" and U+2060 WORD JOINER, which no
 * rekordbox export produces by accident and which reads "Stems" where this hook does not run) as the
 * first child of each of the three folders. This hook gives that row the root row's type and title
 * whenever Engine makes the row's item or sets one of those roles on it, so Engine treats it as its
 * own Stems list and the stock QML treats it exactly like the root row.
 *
 * Why a real m.db row and not a row added to the model only: after every list edit in a folder
 * Engine reads that folder from m.db again and removes the rows m.db does not have (twin, 2026-11-30:
 * a model-only row vanished at the first rename next to it; with a model order unlike m.db's, a
 * sublist ended under the wrong playlist). The marker is in m.db, so Engine's refresh keeps it and
 * only writes its type and title back, through the role setter this hook also wraps.
 *
 * Cost: one role read and compare for each item Engine makes (tree build at insert, a folder's
 * refresh after an edit) and for each title or type it sets; nothing while playing or browsing.
 *
 * Included by engine_ui_hook.c (armhf: 5.4.0 and 5.4.0-sclive4) and by test_stems_folder_row.c. */
#ifndef ENGINEX_STEMS_FOLDER_ROW_H
#define ENGINEX_STEMS_FOLDER_ROW_H

#include <stdint.h>
#include <string.h>

_Static_assert(sizeof(void *) == 4, "stems_folder_row.h reads 32-bit Qt 6.7 layouts (armhf Engines only)");

enum {
    SFR_NAME_ROLE = 0,       // the list's name: m.db's title, "®©Stems©®" on the root Stems row
    SFR_TITLE_ROLE = 2,      // what the row shows and the path element
    SFR_TITLE_HASH_ROLE = 3, // qHash of the title (ListsModel::setData keeps it with role 2)
    SFR_TYPE_ROLE = 11,
    SFR_STEMS_TYPE = 5,      // ListsModel.Stemslist
};

// Qt 6.7 on 32-bit ARM: a QVariant is 24 bytes, 8-aligned (12 bytes of inline data or a pointer to
// shared data, then the is_shared / is_null / type bits at +16). Kept larger here, never smaller.
typedef struct {
    _Alignas(8) unsigned char b[32];
} sfr_variant;

// Qt 6's QString: {QArrayData *d, char16_t *ptr, qsizetype size}; d is NULL for static data.
struct sfr_qstring {
    void *d;
    const uint16_t *ptr;
    intptr_t size;
};

static const uint16_t sfr_marker[] = {'S', 't', 'e', 'm', 's', 0x2060, 0};
static const uint16_t sfr_title[] = {'S', 't', 'e', 'm', 's', 0};
#define SFR_MARKER_LEN 6
#define SFR_TITLE_LEN 5

// DatabaseModelItem's constructor (item, roles, parent; it returns the item, as ARM constructors
// do), its role setter (item, role, const QVariant &) and its role getter (QVariant out, item, role)
// in each 5.4.0 armhf Engine. The first 8 bytes of each must match; the constructor starts with a
// literal-pool load.
static const struct sfr_site {
    const char *engine;
    uint32_t ctor, set, get;
    uint32_t ctor_prefix[2];
} sfr_sites[] = {
    {"5.4.0", 0xc2fdb4, 0x76a5bc, 0x7689c0, {0xe59f3710, 0xe16d42f4}},         // ldr r3,[pc,#1808]; strd r4,[sp,#-36]!
    {"5.4.0-sclive4", 0xc362c0, 0x772e24, 0x77248c, {0xe59f3710, 0xe16d42f4}}, // ldr r3,[pc,#1808]; strd r4,[sp,#-36]!
};
static const uint32_t sfr_set_prefix[2] = {0xe16d42f4, 0xe1a05001}; // strd r4,[sp,#-36]!; mov r5,r1
static const uint32_t sfr_get_prefix[2] = {0xe16d41f0, 0xe1a04000}; // strd r4,[sp,#-16]!; mov r4,r0

// Is w "ldr rN, [pc, #+-imm]" (a literal-pool load, rN not pc)?
static int sfr_is_pc_literal(uint32_t w) { return (w & 0xff7f0000u) == 0xe51f0000u && (w & 0xf000u) != 0xf000u; }

// The stub that stands for the first 8 bytes at entry when the first is a literal-pool load: it
// loads the same word from its own copy, runs the second instruction and jumps back to entry + 8.
// 0 when the first instruction is not such a load.
static int sfr_pc_literal_stub(uint32_t code[5], uintptr_t entry) {
    const uint32_t w = *(const uint32_t *)entry;
    if (!sfr_is_pc_literal(w)) return 0;
    const uint32_t imm = w & 0xfffu;
    const uintptr_t literal = (w & 0x00800000u) ? entry + 8 + imm : entry + 8 - imm;
    code[0] = 0xe59f0008u | (w & 0xf000u); // ldr rN, [pc, #8]: code[4]
    code[1] = *(const uint32_t *)(entry + 4);
    code[2] = 0xe51ff004u; // ldr pc, [pc, #-4]
    code[3] = (uint32_t)(entry + 8);
    code[4] = *(const uint32_t *)literal;
    return 1;
}

struct sfr_qt {
    // Engine: DatabaseModelItem's role getter (returns a QVariant) and the original role setter.
    void (*get)(sfr_variant *out, const void *item, int role);
    void (*set)(void *item, int role, const sfr_variant *value);
    // QtCore
    void (*v_int)(sfr_variant *self, int value);
    void (*v_uint)(sfr_variant *self, unsigned value);
    void (*v_string)(sfr_variant *self, const struct sfr_qstring *value);
    void (*v_free)(sfr_variant *self);
    const void *(*v_type)(const sfr_variant *self); // QVariant::metaType(): its interface pointer
    const void *string_type;                        // QMetaTypeInterfaceWrapper<QString>::metaType
    unsigned (*hash)(intptr_t size, const uint16_t *data, unsigned seed); // qHash(QStringView, seed)
    // What a marker row is given, made once by sfr_prepare.
    sfr_variant type, title, title_hash;
    int ready;
};

// The QString a variant holds, or NULL when it holds something else.
static const struct sfr_qstring *sfr_string_of(const struct sfr_qt *qt, const sfr_variant *v) {
    if (qt->v_type(v) != qt->string_type) return NULL;
    uint32_t bits;
    memcpy(&bits, v->b + 16, sizeof bits);
    if (bits & 1u) { // is_shared: the value lives in a PrivateShared {ref, offset}
        const unsigned char *shared;
        int32_t offset;
        memcpy(&shared, v->b, sizeof shared);
        memcpy(&offset, shared + 4, sizeof offset);
        return (const struct sfr_qstring *)(const void *)(shared + offset);
    }
    return (const struct sfr_qstring *)(const void *)v->b;
}

// Builds the three values a marker row is given, and checks the QVariant layout this file reads on
// a value it made itself. 0: leave Engine alone.
static int sfr_prepare(struct sfr_qt *qt) {
    if (!qt->get || !qt->set || !qt->v_int || !qt->v_uint || !qt->v_string || !qt->v_free || !qt->v_type ||
        !qt->string_type || !qt->hash)
        return 0;
    const struct sfr_qstring title = {NULL, sfr_title, SFR_TITLE_LEN};
    qt->v_string(&qt->title, &title);
    const struct sfr_qstring *s = sfr_string_of(qt, &qt->title);
    if (!s || s->size != SFR_TITLE_LEN || memcmp(s->ptr, sfr_title, SFR_TITLE_LEN * sizeof *sfr_title)) {
        qt->v_free(&qt->title);
        return 0;
    }
    qt->v_int(&qt->type, SFR_STEMS_TYPE);
    qt->v_uint(&qt->title_hash, qt->hash(SFR_TITLE_LEN, sfr_title, 0));
    qt->ready = 1;
    return 1;
}

// Is this item the marker row rb-bridge writes (by its name role)?
static int sfr_is_marker(const struct sfr_qt *qt, const void *item) {
    sfr_variant v;
    qt->get(&v, item, SFR_NAME_ROLE);
    const struct sfr_qstring *s = sfr_string_of(qt, &v);
    const int marker = s && s->size == SFR_MARKER_LEN && !memcmp(s->ptr, sfr_marker, SFR_MARKER_LEN * sizeof *sfr_marker);
    qt->v_free(&v);
    return marker;
}

// The value a role set on a marker row keeps, or NULL for a role this file leaves alone.
static const sfr_variant *sfr_kept(const struct sfr_qt *qt, int role) {
    switch (role) {
    case SFR_TYPE_ROLE: return &qt->type;
    case SFR_TITLE_ROLE: return &qt->title;
    case SFR_TITLE_HASH_ROLE: return &qt->title_hash;
    default: return NULL;
    }
}

static unsigned sfr_rows_made; // markers turned into Stems rows in this process (first one is logged)

// After Engine made an item: give a marker the Stems row's type and title. 1 if it was a marker.
static int sfr_after_make(struct sfr_qt *qt, void *item) {
    if (!qt->ready || !item || !sfr_is_marker(qt, item)) return 0;
    qt->set(item, SFR_TYPE_ROLE, &qt->type);
    qt->set(item, SFR_TITLE_ROLE, &qt->title);
    qt->set(item, SFR_TITLE_HASH_ROLE, &qt->title_hash);
    __atomic_add_fetch(&sfr_rows_made, 1, __ATOMIC_RELAXED);
    return 1;
}

// Engine sets a role on an item: the value to set instead (a marker keeps its Stems values).
static const sfr_variant *sfr_before_set(const struct sfr_qt *qt, const void *item, int role, const sfr_variant *value) {
    if (!qt->ready || (role != SFR_TYPE_ROLE && role != SFR_TITLE_ROLE && role != SFR_TITLE_HASH_ROLE)) return value;
    return sfr_is_marker(qt, item) ? sfr_kept(qt, role) : value;
}

#endif
