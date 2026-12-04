/* #381: Roll pad mode Hide Triplets (roll_hide_triplets=1 in settings.conf) and
 * Mixstream Pro 26 Beat FX descriptor checks.
 *
 * Native arm64 (ASan + UBSan) on the build host:
 *   gcc -std=gnu11 -O1 -g -Wall -Wextra -Werror=missing-field-initializers \
 *       -fsanitize=address,undefined -fno-omit-frame-pointer \
 *       tools/ui-mod/test_roll_triplets.c -ldl -lpthread -lm -o /var/tmp/test_roll_triplets_a64
 *   /var/tmp/test_roll_triplets_a64
 *
 * Native armhf on the build host:
 *   arm-linux-gnueabihf-gcc -std=gnu11 -O2 -Wall -Wextra -Werror=missing-field-initializers \
 *       tools/ui-mod/test_roll_triplets.c -ldl -lpthread -lm -o /var/tmp/test_roll_triplets_armhf
 *   /var/tmp/test_roll_triplets_armhf
 */
#define ENGINE_UI_HOOK_TEST
int hook_test_engine;
#include "engine_ui_hook.c"
#include <assert.h>

static const unsigned char COLOR_GREEN[16] = {
    0x01, 0x00, 0xff, 0xff, 0x00, 0x00, 0xff, 0xff,
    0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
};
static const unsigned char COLOR_TRIPLET[16] = {
    0x01, 0x00, 0xff, 0xff, 0xaa, 0xaa, 0x22, 0x22,
    0xff, 0xff, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
};

static void init_stock_table(struct engine_roll_entry table[8]) {
    static const struct {
        uint32_t divider;
        const char *label;
        int triplet;
    } stock[8] = {
        {32u, "1/8", 0},  {24u, "1/4T", 1}, {16u, "1/4", 0}, {12u, "1/2T", 1},
        {8u,  "1/2", 0},  {6u,  "1T", 1},   {4u,  "1", 0},   {2u,  "2", 0},
    };
    memset(table, 0x5a, sizeof(struct engine_roll_entry) * 8);
    for (size_t i = 0; i < 8; i++) {
        size_t len = strlen(stock[i].label);
        table[i].divider = stock[i].divider;
        table[i].str_ptr = table[i].local_buf;
        table[i].str_len = len;
        memset(table[i].local_buf, 0xaa, sizeof table[i].local_buf);
        memcpy(table[i].local_buf, stock[i].label, len + 1);
        memcpy(table[i].qcolor, stock[i].triplet ? COLOR_TRIPLET : COLOR_GREEN, 16);
    }
}

static void assert_straight_table(const struct engine_roll_entry table[8]) {
    static const struct {
        uint32_t divider;
        const char *label;
    } want[8] = {
        {128u, "1/32"}, {64u, "1/16"}, {32u, "1/8"}, {16u, "1/4"},
        {8u,   "1/2"},  {4u,  "1"},    {2u,  "2"},   {1u,  "4"},
    };
    for (size_t i = 0; i < 8; i++) {
        size_t len = strlen(want[i].label);
        assert(table[i].divider == want[i].divider);
        assert(table[i].str_ptr == table[i].local_buf);
        assert(table[i].str_len == len);
        assert(strcmp(table[i].local_buf, want[i].label) == 0);
        for (size_t k = len; k < sizeof table[i].local_buf; k++)
            assert(table[i].local_buf[k] == '\0');
        assert(memcmp(table[i].qcolor, COLOR_GREEN, 16) == 0);
    }
}

static void test_build_descriptors(void) {
#if defined(__aarch64__)
    assert(sizeof(struct engine_roll_entry) == 0x38);
    assert(offsetof(struct engine_roll_entry, str_ptr) == 0x08);
    assert(offsetof(struct engine_roll_entry, str_len) == 0x10);
    assert(offsetof(struct engine_roll_entry, local_buf) == 0x18);
    assert(offsetof(struct engine_roll_entry, qcolor) == 0x28);
    assert(sizeof engine_builds / sizeof *engine_builds == 1);
    assert(!strcmp(engine_builds[0].name, "5.4.0-az04"));
    assert(engine_builds[0].roll_table == 0x03070c30u);
#else
    assert(sizeof(struct engine_roll_entry) == 0x2c);
    assert(offsetof(struct engine_roll_entry, str_ptr) == 0x04);
    assert(offsetof(struct engine_roll_entry, str_len) == 0x08);
    assert(offsetof(struct engine_roll_entry, local_buf) == 0x0c);
    assert(offsetof(struct engine_roll_entry, qcolor) == 0x1c);
    int saw_gen1 = 0, saw_sclive4 = 0;
    for (size_t b = 0; b < sizeof engine_builds / sizeof *engine_builds; b++) {
        if (!strcmp(engine_builds[b].name, "5.4.0")) {
            assert(engine_builds[b].roll_table == 0x02e15850u);
            int found_fx = 0;
            for (unsigned i = 0; i < engine_builds[b].edit_count; i++) {
                const struct engine_edit *e = &engine_builds[b].edits[i];
                if (e->offset == 0x00e658d8u) {
                    assert(e->size == 4 && e->group == EDIT_MIXSTREAM_FX && e->feature == HF_SWEEP_FX);
                    assert(!memcmp(e->expected, "\x52\x00\x00\x0a", 4));
                    assert(!memcmp(e->replacement, "\x00\xf0\x20\xe3", 4));
                    found_fx = 1;
                }
            }
            assert(found_fx);
            saw_gen1 = 1;
        } else if (!strcmp(engine_builds[b].name, "5.4.0-sclive4")) {
            assert(engine_builds[b].roll_table == 0x02e95a20u);
            int found_fx = 0;
            for (unsigned i = 0; i < engine_builds[b].edit_count; i++) {
                const struct engine_edit *e = &engine_builds[b].edits[i];
                if (e->offset == 0x00e76364u) {
                    assert(e->size == 4 && e->group == EDIT_MIXSTREAM_FX && e->feature == HF_SWEEP_FX);
                    assert(!memcmp(e->expected, "\x54\x00\x00\x0a", 4));
                    assert(!memcmp(e->replacement, "\x00\xf0\x20\xe3", 4));
                    found_fx = 1;
                }
            }
            assert(found_fx);
            saw_sclive4 = 1;
        }
    }
    assert(saw_gen1 && saw_sclive4);
#endif
    puts("roll_table VMAs, ABI layout, and Mixstream 26 Beat FX descriptors: PASS");
}

static void test_apply_happy_path(void) {
    struct engine_roll_entry table[8];
    init_stock_table(table);
    assert(apply_roll_hide_triplets(table) == 1);
    assert_straight_table(table);
    /* A second call on the already-rewritten table fails closed without mutating anything. */
    struct engine_roll_entry snapshot[8];
    memcpy(snapshot, table, sizeof snapshot);
    assert(apply_roll_hide_triplets(table) == 0);
    assert(memcmp(table, snapshot, sizeof snapshot) == 0);
    puts("apply_roll_hide_triplets rewrites stock table to straight 1/32..4 + green QColor: PASS");
}

static void test_fail_closed(void) {
    assert(apply_roll_hide_triplets(NULL) == 0);

    /* 1. Mismatched dividers fail closed without modifying any byte. */
    static const size_t div_indices[] = {0, 1, 3, 5, 7};
    for (size_t k = 0; k < sizeof div_indices / sizeof *div_indices; k++) {
        struct engine_roll_entry table[8], before[8];
        init_stock_table(table);
        table[div_indices[k]].divider ^= 1u;
        memcpy(before, table, sizeof before);
        assert(apply_roll_hide_triplets(table) == 0);
        assert(memcmp(table, before, sizeof before) == 0);
    }

    /* 2. Non-SSO _M_p pointers fail closed without modifying any byte. */
    char external_str[] = "1/4T";
    static const size_t ptr_indices[] = {0, 1, 3, 5, 7};
    for (size_t k = 0; k < sizeof ptr_indices / sizeof *ptr_indices; k++) {
        struct engine_roll_entry table[8], before[8];
        init_stock_table(table);
        table[ptr_indices[k]].str_ptr = external_str;
        memcpy(before, table, sizeof before);
        assert(apply_roll_hide_triplets(table) == 0);
        assert(memcmp(table, before, sizeof before) == 0);
    }

    /* 3. Wrong label or non-NUL-terminated string on entry[1] fails closed. */
    {
        struct engine_roll_entry table[8], before[8];
        init_stock_table(table);
        memcpy(table[1].local_buf, "1/4X", 5);
        memcpy(before, table, sizeof before);
        assert(apply_roll_hide_triplets(table) == 0);
        assert(memcmp(table, before, sizeof before) == 0);
    }
    {
        struct engine_roll_entry table[8], before[8];
        init_stock_table(table);
        table[1].local_buf[4] = '!'; /* missing NUL terminator */
        memcpy(before, table, sizeof before);
        assert(apply_roll_hide_triplets(table) == 0);
        assert(memcmp(table, before, sizeof before) == 0);
    }
    {
        struct engine_roll_entry table[8], before[8];
        init_stock_table(table);
        table[0].str_len = 16; /* out-of-range SSO length */
        memcpy(before, table, sizeof before);
        assert(apply_roll_hide_triplets(table) == 0);
        assert(memcmp(table, before, sizeof before) == 0);
    }
    puts("apply_roll_hide_triplets fails closed on corrupt divider, non-SSO ptr, or wrong label: PASS");
}

static void write_text(const char *path, const char *content) {
    FILE *f = fopen(path, "w");
    assert(f);
    assert(fputs(content, f) >= 0);
    assert(fclose(f) == 0);
}

static void test_settings_and_atexit_gate(void) {
    char dir[] = "/tmp/roll-triplets-XXXXXX";
    assert(mkdtemp(dir) != NULL);
    char conf[256], disable_conf[256];
    snprintf(conf, sizeof conf, "%s/settings.conf", dir);
    snprintf(disable_conf, sizeof disable_conf, "%s/hook-disable.conf", dir);

    const char *saved_settings = four_deck_settings;
    const char *saved_hf_path = hf_path;
    const struct engine_build *saved_build = build;
    uintptr_t saved_base = __atomic_load_n(&hook_engine_base, __ATOMIC_ACQUIRE);

    four_deck_settings = conf;
    hf_path = disable_conf;
    hf_reload();

    /* Synthetic build pointing at a stack RollEntry[8] table at offset 0x1000. */
    struct engine_roll_entry table[8], before[8];
    init_stock_table(table);
    memcpy(before, table, sizeof before);

    struct engine_build fake_build = engine_builds[0];
    fake_build.roll_table = 0x1000u;
    build = &fake_build;
    uintptr_t fake_base = (uintptr_t)table - fake_build.roll_table;
    __atomic_store_n(&hook_engine_base, fake_base, __ATOMIC_RELEASE);

    /* 1. Missing settings.conf leaves table untouched and preserves errno. */
    unlink(conf);
    errno = EAGAIN;
    assert(roll_hide_triplets_enabled() == 0);
    assert(errno == EAGAIN);
    assert(roll_maybe_hide_triplets(table) == 0);
    assert(memcmp(table, before, sizeof before) == 0);

    /* 2. roll_hide_triplets=0 leaves table untouched. */
    write_text(conf, "lang=en\nroll_hide_triplets=0\n");
    assert(roll_hide_triplets_enabled() == 0);
    assert(roll_maybe_hide_triplets(table) == 0);
    assert(memcmp(table, before, sizeof before) == 0);

    /* 3. Later =0 overrides earlier =1; key prefix collisions do not match. */
    write_text(conf, "roll_hide_triplets=1\nroll_hide_triplets=0\nxroll_hide_triplets=1\nroll_hide_triplets=10\n");
    assert(roll_hide_triplets_enabled() == 0);
    assert(roll_maybe_hide_triplets(table) == 0);
    assert(memcmp(table, before, sizeof before) == 0);

    /* 4b. Case-insensitive roll_hide_triplets=TRUE / True matches Go settings parser. */
    write_text(conf, "roll_hide_triplets=TRUE\n");
    assert(roll_hide_triplets_enabled() == 1);
    write_text(conf, "roll_hide_triplets=True\r\n");
    assert(roll_hide_triplets_enabled() == 1);
    write_text(conf, "roll_hide_triplets=FALSE\n");
    assert(roll_hide_triplets_enabled() == 0);

    /* 4c. mixstream_board() gates EDIT_MIXSTREAM_FX strictly to NH08 / NH08S / NH10. */
    char prod_path[256];
    snprintf(prod_path, sizeof prod_path, "%s/product-code", dir);
    const char *saved_prod = product_code_path;
    product_code_path = prod_path;
    write_text(prod_path, "NH08\n");  assert(mixstream_board() == 1);
    write_text(prod_path, "NH08S\n"); assert(mixstream_board() == 1);
    write_text(prod_path, "NH10\n");  assert(mixstream_board() == 1);
    write_text(prod_path, "JP07\n");  assert(mixstream_board() == 0);
    write_text(prod_path, "JC11\n");  assert(mixstream_board() == 0);
    write_text(prod_path, "JP21\n");  assert(mixstream_board() == 0);
    write_text(prod_path, "JC11S\n"); assert(mixstream_board() == 0);
    product_code_path = saved_prod;
    unlink(prod_path);

    /* 4. roll_hide_triplets=1 without trailing newline enables it, but non-matching obj is ignored. */
    write_text(conf, "lang=zh-Hans\r\nroll_hide_triplets=1");
    assert(roll_hide_triplets_enabled() == 1);
    assert(roll_maybe_hide_triplets((char *)table + 4) == 0);
    assert(memcmp(table, before, sizeof before) == 0);

    /* 5. Disabling HF_UI_PACKS via hook-disable.conf suppresses rewriting. */
    write_text(disable_conf, "ui-packs\n");
    hf_reload();
    assert(!hf_on(HF_UI_PACKS));
    assert(roll_maybe_hide_triplets(table) == 0);
    assert(memcmp(table, before, sizeof before) == 0);

    /* 6. Re-enabling HF_UI_PACKS with roll_hide_triplets=1 and matching obj rewrites the table! */
    unlink(disable_conf);
    hf_reload();
    assert(hf_on(HF_UI_PACKS));
    assert(roll_maybe_hide_triplets(table) == 1);
    assert_straight_table(table);

    four_deck_settings = saved_settings;
    hf_path = saved_hf_path;
    hf_reload();
    build = saved_build;
    __atomic_store_n(&hook_engine_base, saved_base, __ATOMIC_RELEASE);
    unlink(conf);
    unlink(disable_conf);
    rmdir(dir);
    puts("roll_hide_triplets settings.conf + HF_UI_PACKS + obj-address gating: PASS");
}

int main(void) {
    test_build_descriptors();
    test_apply_happy_path();
    test_fail_closed();
    test_settings_and_atexit_gate();
    puts("test_roll_triplets: ALL PASS");
    return 0;
}
