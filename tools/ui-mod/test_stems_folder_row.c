/* Engine's own Stems row inside the rekordbox Three Folders (stems_folder_row.h).
 *
 * Native armhf on the build host (the header reads 32-bit Qt layouts):
 *   arm-linux-gnueabihf-gcc -std=gnu11 -O2 -Wall -Wextra -Werror tools/ui-mod/test_stems_folder_row.c -o /tmp/test_stems_folder_row
 *   /tmp/test_stems_folder_row [<5.4.0 Engine> <5.4.0-sclive4 Engine>]
 * With the two stock Engines it also checks the hook's sites in them (first 8 bytes, the literal
 * each constructor loads). Fakes stand for Engine's items and QtCore below; the stub test
 * runs a relocated literal-pool load for real. */
#define _GNU_SOURCE
#include <assert.h>
#include <elf.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>

#include "stems_folder_row.h"

#if !defined(__arm__)
#error armhf test: the stub test runs A32 code and the header reads 32-bit layouts
#endif

/* Fake QtCore: a variant keeps its payload at +0 (a QString inline, as Qt does for 12 bytes), the
 * is_shared bit at +16 like Qt, and a fake type tag at +24 that v_type returns. */
enum { T_NULL, T_INT, T_UINT, T_STRING };
static const int fake_types[4];
#define TYPE_OF(t) ((const void *)&fake_types[t])
static int v_live; // variants made and not freed (copies of item roles count too)

static void set_bits(sfr_variant *v, uint32_t bits) { memcpy(v->b + 16, &bits, 4); }
static void set_tag(sfr_variant *v, int t) {
    const void *p = TYPE_OF(t);
    memcpy(v->b + 24, &p, sizeof p);
}
static void f_int(sfr_variant *v, int x) {
    memset(v, 0, sizeof *v);
    memcpy(v->b, &x, 4);
    set_tag(v, T_INT);
    v_live++;
}
static void f_uint(sfr_variant *v, unsigned x) {
    memset(v, 0, sizeof *v);
    memcpy(v->b, &x, 4);
    set_tag(v, T_UINT);
    v_live++;
}
static void f_string(sfr_variant *v, const struct sfr_qstring *s) {
    memset(v, 0, sizeof *v);
    memcpy(v->b, s, sizeof *s);
    set_tag(v, T_STRING);
    v_live++;
}
static void f_free(sfr_variant *v) {
    v_live--;
    memset(v, 0xa5, sizeof *v);
}
static const void *f_type(const sfr_variant *v) {
    const void *p;
    memcpy(&p, v->b + 24, sizeof p);
    return p;
}
static unsigned f_hash(intptr_t size, const uint16_t *data, unsigned seed) {
    unsigned h = 2166136261u ^ seed;
    for (intptr_t i = 0; i < size; i++) h = (h ^ data[i]) * 16777619u;
    return h;
}

/* Fake DatabaseModelItem: a role table like Engine's (role, value). */
struct item {
    int roles[16];
    sfr_variant values[16];
    int n;
    int sets; // calls of the original setter
};
static sfr_variant *find(struct item *it, int role) {
    for (int i = 0; i < it->n; i++)
        if (it->roles[i] == role) return &it->values[i];
    return NULL;
}
static void f_get(sfr_variant *out, const void *item, int role) {
    sfr_variant *v = find((struct item *)item, role);
    if (v) memcpy(out, v, sizeof *out);
    else {
        memset(out, 0, sizeof *out);
        set_bits(out, 2); // is_null
        set_tag(out, T_NULL);
    }
    v_live++;
}
static void f_set(void *item, int role, const sfr_variant *value) {
    struct item *it = item;
    sfr_variant *v = find(it, role);
    if (!v) {
        it->roles[it->n] = role;
        v = &it->values[it->n++];
    }
    memcpy(v, value, sizeof *v);
    it->sets++;
}

static struct sfr_qt fake_qt(void) {
    struct sfr_qt qt = {.get = f_get, .set = f_set, .v_int = f_int, .v_uint = f_uint, .v_string = f_string, .v_free = f_free,
                        .v_type = f_type, .string_type = TYPE_OF(T_STRING), .hash = f_hash};
    return qt;
}

static uint16_t names[8][16]; // the strings fake items point at
static void put_string(struct item *it, int role, const char *ascii, uint16_t extra, int slot) {
    size_t n = strlen(ascii);
    for (size_t i = 0; i < n; i++) names[slot][i] = (uint16_t)ascii[i];
    if (extra) names[slot][n++] = extra;
    struct sfr_qstring s = {NULL, names[slot], (intptr_t)n};
    sfr_variant v;
    f_string(&v, &s);
    v_live--; // the item owns it
    f_set(it, role, &v);
    it->sets = 0;
}
static void put_int(struct item *it, int role, int x) {
    sfr_variant v;
    f_int(&v, x);
    v_live--;
    f_set(it, role, &v);
    it->sets = 0;
}
static int int_of(struct item *it, int role) {
    int x;
    memcpy(&x, find(it, role)->b, 4);
    return x;
}
static int string_is(struct item *it, int role, const uint16_t *want, intptr_t len) {
    const sfr_variant *v = find(it, role);
    struct sfr_qstring s;
    memcpy(&s, v->b, sizeof s);
    return f_type(v) == TYPE_OF(T_STRING) && s.size == len && !memcmp(s.ptr, want, (size_t)len * 2);
}

// A marker playlist row as Engine makes it from m.db: name and title the m.db title, type 3.
static void marker_row(struct item *it, int slot) {
    memset(it, 0, sizeof *it);
    put_string(it, SFR_NAME_ROLE, "Stems", 0x2060, slot);
    put_string(it, SFR_TITLE_ROLE, "Stems", 0x2060, slot);
    put_int(it, SFR_TYPE_ROLE, 3);
    put_int(it, 10, 13);
}

static void test_prepare(void) {
    struct sfr_qt qt = fake_qt();
    v_live = 0;
    assert(sfr_prepare(&qt) && qt.ready);
    const struct sfr_qstring *s = sfr_string_of(&qt, &qt.title);
    assert(s && s->size == SFR_TITLE_LEN && !memcmp(s->ptr, sfr_title, 10));
    int t;
    unsigned h;
    memcpy(&t, qt.type.b, 4);
    memcpy(&h, qt.title_hash.b, 4);
    assert(t == SFR_STEMS_TYPE && f_type(&qt.type) == TYPE_OF(T_INT));
    assert(h == f_hash(SFR_TITLE_LEN, sfr_title, 0) && f_type(&qt.title_hash) == TYPE_OF(T_UINT));
    assert(v_live == 3); // the three kept values live as long as Engine
    // Anything missing: leave Engine alone.
    struct sfr_qt no_hash = fake_qt();
    no_hash.hash = NULL;
    assert(!sfr_prepare(&no_hash) && !no_hash.ready);
}

// QtCore's QVariant not laid out as this file reads it: nothing is installed.
static void s_string_elsewhere(sfr_variant *v, const struct sfr_qstring *s) {
    memset(v, 0, sizeof *v);
    memcpy(v->b + 4, s, sizeof *s); // payload at a different offset
    set_tag(v, T_STRING);
    v_live++;
}
static void test_layout_check(void) {
    struct sfr_qt qt = fake_qt();
    qt.v_string = s_string_elsewhere;
    v_live = 0;
    assert(!sfr_prepare(&qt) && !qt.ready);
    assert(v_live == 0);
    struct item it;
    marker_row(&it, 0);
    assert(!sfr_after_make(&qt, &it) && it.sets == 0);
    sfr_variant v;
    f_int(&v, 3);
    assert(sfr_before_set(&qt, &it, SFR_TYPE_ROLE, &v) == &v);
}

static void test_marker_made(void) {
    struct sfr_qt qt = fake_qt();
    assert(sfr_prepare(&qt));
    struct item it;
    marker_row(&it, 0);
    const int live = v_live;
    const unsigned before = sfr_rows_made;
    assert(sfr_after_make(&qt, &it));
    assert(sfr_rows_made == before + 1);
    assert(int_of(&it, SFR_TYPE_ROLE) == SFR_STEMS_TYPE);
    assert(string_is(&it, SFR_TITLE_ROLE, sfr_title, SFR_TITLE_LEN));
    unsigned h;
    memcpy(&h, find(&it, SFR_TITLE_HASH_ROLE)->b, 4);
    assert(h == f_hash(SFR_TITLE_LEN, sfr_title, 0));
    // Its own name and list id stay what m.db says: Engine's refresh knows the row by them.
    assert(string_is(&it, SFR_NAME_ROLE, sfr_marker, SFR_MARKER_LEN));
    assert(int_of(&it, 10) == 13);
    assert(v_live == live); // the name read was freed
}

static void test_other_rows_untouched(void) {
    struct sfr_qt qt = fake_qt();
    assert(sfr_prepare(&qt));
    struct item root, plain, dj_stems, longer, numbered;
    // The root Stems row Engine makes itself: "®©Stems©®", type 5.
    memset(&root, 0, sizeof root);
    static const uint16_t engine_name[] = {0xae, 0xa9, 'S', 't', 'e', 'm', 's', 0xa9, 0xae};
    struct sfr_qstring rs = {NULL, engine_name, 9};
    sfr_variant v;
    f_string(&v, &rs);
    v_live--;
    f_set(&root, SFR_NAME_ROLE, &v);
    put_int(&root, SFR_TYPE_ROLE, 5);
    memset(&plain, 0, sizeof plain);
    put_string(&plain, SFR_NAME_ROLE, "Sets", 0, 1);
    put_int(&plain, SFR_TYPE_ROLE, 3);
    // A DJ's own playlist called Stems is a playlist, not the marker.
    memset(&dj_stems, 0, sizeof dj_stems);
    put_string(&dj_stems, SFR_NAME_ROLE, "Stems", 0, 2);
    put_int(&dj_stems, SFR_TYPE_ROLE, 3);
    memset(&longer, 0, sizeof longer); // the marker and one unit more
    static const uint16_t longer_name[] = {'S', 't', 'e', 'm', 's', 0x2060, 'X'};
    struct sfr_qstring ls = {NULL, longer_name, 7};
    f_string(&v, &ls);
    v_live--;
    f_set(&longer, SFR_NAME_ROLE, &v);
    // An item whose name role is no string (or missing) is no marker, and reading it is safe.
    memset(&numbered, 0, sizeof numbered);
    put_int(&numbered, SFR_NAME_ROLE, 0x2060);
    struct item empty;
    memset(&empty, 0, sizeof empty);
    struct item *rows[] = {&root, &plain, &dj_stems, &longer, &numbered, &empty};
    const int live = v_live;
    for (unsigned i = 0; i < sizeof rows / sizeof *rows; i++) {
        rows[i]->sets = 0;
        assert(!sfr_after_make(&qt, rows[i]));
        assert(rows[i]->sets == 0);
        sfr_variant t;
        f_int(&t, 3);
        for (int role = 0; role < 16; role++) assert(sfr_before_set(&qt, rows[i], role, &t) == &t);
        f_free(&t);
    }
    assert(v_live == live);
    assert(int_of(&root, SFR_TYPE_ROLE) == 5 && int_of(&plain, SFR_TYPE_ROLE) == 3 && int_of(&dj_stems, SFR_TYPE_ROLE) == 3);
}

// Engine's refresh of a folder writes m.db's type and title back onto the marker's item (twin,
// 2026-11-30): the marker keeps the Stems values; its other roles go through as Engine sets them.
static void test_refresh_keeps_stems(void) {
    struct sfr_qt qt = fake_qt();
    assert(sfr_prepare(&qt));
    struct item it;
    marker_row(&it, 4);
    assert(sfr_after_make(&qt, &it));
    sfr_variant three, title, hash, id, name;
    f_int(&three, 3);
    struct sfr_qstring ms = {NULL, sfr_marker, SFR_MARKER_LEN};
    f_string(&title, &ms);
    f_uint(&hash, f_hash(SFR_MARKER_LEN, sfr_marker, 0));
    f_int(&id, 14);
    f_string(&name, &ms);
    const int live = v_live;
    assert(sfr_before_set(&qt, &it, SFR_TYPE_ROLE, &three) == &qt.type);
    assert(sfr_before_set(&qt, &it, SFR_TITLE_ROLE, &title) == &qt.title);
    assert(sfr_before_set(&qt, &it, SFR_TITLE_HASH_ROLE, &hash) == &qt.title_hash);
    assert(sfr_before_set(&qt, &it, 10, &id) == &id);
    assert(sfr_before_set(&qt, &it, SFR_NAME_ROLE, &name) == &name);
    assert(sfr_before_set(&qt, &it, 15, &three) == &three);
    assert(v_live == live);
    // As the wrapped setter does it: set what sfr_before_set returns.
    f_set(&it, SFR_TYPE_ROLE, sfr_before_set(&qt, &it, SFR_TYPE_ROLE, &three));
    f_set(&it, SFR_TITLE_ROLE, sfr_before_set(&qt, &it, SFR_TITLE_ROLE, &title));
    assert(int_of(&it, SFR_TYPE_ROLE) == SFR_STEMS_TYPE && string_is(&it, SFR_TITLE_ROLE, sfr_title, SFR_TITLE_LEN));
}

// A string QVariant whose value lives in Qt's shared block (is_shared): read through the block.
static void test_shared_string(void) {
    struct sfr_qt qt = fake_qt();
    assert(sfr_prepare(&qt));
    struct {
        int32_t ref, offset;
        struct sfr_qstring s;
    } block = {1, 8, {NULL, sfr_marker, SFR_MARKER_LEN}};
    struct item it;
    memset(&it, 0, sizeof it);
    sfr_variant v;
    memset(&v, 0, sizeof v);
    void *p = &block;
    memcpy(v.b, &p, sizeof p);
    set_bits(&v, 1);
    set_tag(&v, T_STRING);
    f_set(&it, SFR_NAME_ROLE, &v);
    put_int(&it, SFR_TYPE_ROLE, 3);
    assert(sfr_after_make(&qt, &it) && int_of(&it, SFR_TYPE_ROLE) == SFR_STEMS_TYPE);
}

// The 5.4.0 constructors start with a literal-pool load: the stub must load the same word and go on
// at entry + 8. Built and run for real: ldr r0,[pc,#4]; add r0,r0,#1; bx lr; .word 0x12345678.
static void test_pc_literal_stub(void) {
    uint32_t *fn = mmap(NULL, 4096, PROT_READ | PROT_WRITE | PROT_EXEC, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    uint32_t *stub = mmap(NULL, 4096, PROT_READ | PROT_WRITE | PROT_EXEC, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    assert(fn != MAP_FAILED && stub != MAP_FAILED);
    fn[0] = 0xe59f0004; // ldr r0, [pc, #4]
    fn[1] = 0xe2800001; // add r0, r0, #1
    fn[2] = 0xe12fff1e; // bx lr
    fn[3] = 0x12345678;
    __builtin___clear_cache((char *)fn, (char *)(fn + 4));
    assert(((uint32_t (*)(void))(uintptr_t)fn)() == 0x12345679);
    uint32_t code[5];
    assert(sfr_pc_literal_stub(code, (uintptr_t)fn));
    assert(code[0] == 0xe59f0008 && code[1] == fn[1] && code[2] == 0xe51ff004 && code[3] == (uint32_t)(uintptr_t)(fn + 2) &&
           code[4] == 0x12345678);
    memcpy(stub, code, sizeof code);
    __builtin___clear_cache((char *)stub, (char *)(stub + 5));
    fn[3] = 0; // the stub reads its own copy, not the original pool
    __builtin___clear_cache((char *)fn, (char *)(fn + 4));
    assert(((uint32_t (*)(void))(uintptr_t)stub)() == 0x12345679);
    // A negative offset, another register.
    fn[8] = 0xe51f3010; // ldr r3, [pc, #-16] at fn+32: fn+24
    fn[9] = 0xe16d42f4;
    fn[6] = 0xcafef00d;
    assert(sfr_pc_literal_stub(code, (uintptr_t)(fn + 8)) && code[0] == 0xe59f3008 && code[4] == 0xcafef00d);
    // Not literal loads: none, or a load into pc.
    assert(!sfr_pc_literal_stub(code, (uintptr_t)(fn + 9)));
    fn[10] = 0xe59ff004; // ldr pc, [pc, #4]
    assert(!sfr_pc_literal_stub(code, (uintptr_t)(fn + 10)));
    // One site per 5.4.0 armhf Engine, and both constructors start with a literal-pool load.
    assert(sizeof sfr_sites / sizeof *sfr_sites == 2);
    assert(!strcmp(sfr_sites[0].engine, "5.4.0") && !strcmp(sfr_sites[1].engine, "5.4.0-sclive4"));
    assert(sfr_is_pc_literal(sfr_sites[0].ctor_prefix[0]) && sfr_is_pc_literal(sfr_sites[1].ctor_prefix[0]));
    munmap(fn, 4096);
    munmap(stub, 4096);
}

// The hook's sites in a stock Engine file: the bytes each must start with.
static const unsigned char *file_at(const unsigned char *elf, size_t size, uint32_t vaddr) {
    const Elf32_Ehdr *eh = (const Elf32_Ehdr *)elf;
    for (int i = 0; i < eh->e_phnum; i++) {
        const Elf32_Phdr *ph = (const Elf32_Phdr *)(elf + eh->e_phoff + (size_t)i * eh->e_phentsize);
        if (ph->p_type == PT_LOAD && vaddr >= ph->p_vaddr && vaddr + 8 <= ph->p_vaddr + ph->p_filesz &&
            ph->p_offset + (vaddr - ph->p_vaddr) + 8 <= size)
            return elf + ph->p_offset + (vaddr - ph->p_vaddr);
    }
    return NULL;
}
static void check_engine(const char *path, const struct sfr_site *s) {
    FILE *f = fopen(path, "rb");
    assert(f);
    fseek(f, 0, SEEK_END);
    size_t size = (size_t)ftell(f);
    rewind(f);
    unsigned char *elf = malloc(size);
    assert(elf && fread(elf, 1, size, f) == size);
    fclose(f);
    assert(!memcmp(elf, ELFMAG, SELFMAG) && elf[EI_CLASS] == ELFCLASS32);
    const unsigned char *ctor = file_at(elf, size, s->ctor), *set = file_at(elf, size, s->set), *get = file_at(elf, size, s->get);
    assert(ctor && set && get);
    assert(!memcmp(ctor, s->ctor_prefix, 8));
    assert(!memcmp(set, sfr_set_prefix, 8));
    assert(!memcmp(get, sfr_get_prefix, 8));
    if (sfr_is_pc_literal(s->ctor_prefix[0])) { // the word the stub copies must be in the file
        const uint32_t imm = s->ctor_prefix[0] & 0xfffu;
        const uint32_t literal = (s->ctor_prefix[0] & 0x00800000u) ? s->ctor + 8 + imm : s->ctor + 8 - imm;
        assert(file_at(elf, size, literal));
    }
    printf("ok: %s sites in %s\n", s->engine, path);
    free(elf);
}

int main(int argc, char **argv) {
    test_prepare();
    test_layout_check();
    test_marker_made();
    test_other_rows_untouched();
    test_refresh_keeps_stems();
    test_shared_string();
    test_pc_literal_stub();
    if (argc == 3) {
        check_engine(argv[1], &sfr_sites[0]);
        check_engine(argv[2], &sfr_sites[1]);
    } else {
        printf("note: no stock Engines given, site bytes not checked\n");
    }
    printf("test_stems_folder_row: all passed\n");
    return 0;
}
