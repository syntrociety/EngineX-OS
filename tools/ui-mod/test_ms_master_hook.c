/* Actual master callback, native AZ04 and armhf, including mono output.
 * gcc -O2 tools/ui-mod/test_ms_master_hook.c -ldl -lpthread -lm -o /tmp/test_ms_master_hook && /tmp/test_ms_master_hook
 * arm-linux-gnueabihf-gcc -O2 tools/ui-mod/test_ms_master_hook.c -ldl -lpthread -lm -o /tmp/test_ms_master_hook-armhf && /tmp/test_ms_master_hook-armhf
 */
#define ENGINE_UI_HOOK_TEST
int hook_test_engine;
#include "engine_ui_hook.c"
#include <assert.h>
#include <math.h>
#include <sys/mount.h>
static uint32_t copy_input(void *h, void *c, int ic, const float *const *in,
                           int oc, float *const *out, int frames) {
    (void)h; (void)c; assert(ic == oc);
    for (int ch = 0; ch < oc; ++ch) memcpy(out[ch], in[ch], (size_t)frames * sizeof(float));
    return 7;
}
static void write_file(const char *path, const char *text) {
    char tmp[PATH_MAX];
    snprintf(tmp, sizeof tmp, "%s.tmp", path);
    FILE *f = fopen(tmp, "w");
    assert(f);
    assert(fputs(text, f) >= 0);
    assert(!fclose(f));
    assert(!rename(tmp, path));
}
static void test_master_inert_for_fx_settings(void) {
    char dir[] = "/tmp/fx-declutter-XXXXXX";
    assert(mkdtemp(dir));
    char board_path[PATH_MAX], conf_path[PATH_MAX];
    snprintf(board_path, sizeof board_path, "%s/product-code", dir);
    product_code_path = board_path;
    if (unshare(CLONE_NEWNS) == 0 && mount("none", "/", NULL, MS_REC | MS_PRIVATE, NULL) == 0) {
        mkdir("/data", 0755);
        assert(mount("tmpfs", "/data", "tmpfs", 0, NULL) == 0);
        mkdir("/data/enginex", 0755);
        mkdir(UI_ROOT, 0755);
        snprintf(conf_path, sizeof conf_path, "%s/settings.conf", UI_ROOT);
    } else {
        snprintf(conf_path, sizeof conf_path, "%s/settings.conf", dir);
        four_deck_settings = conf_path;
    }
    write_file(board_path, "JP07\n");
    write_file(conf_path, "upfader_echo=1\npioneer_fx=off\nfx_time_mode=ms\nfx_time_ms=250\nhifi_output=1\n");
    lim_start_poll();
    usleep(180000);

    // Every 5.4.0 build and board uses native per-channel Transition FX and per-channel Color FX,
    // never legacy master-bus Echo Out, Pioneer FX, or Hi-Fi shelf: master output stays dry bit-for-bit,
    // while fx_time_ms is still parsed for PRIME 4 PX Beat FX.
    static const char *const boards[] = {"JP07\n", "JP08\n", "JP13\n", "JP14\n", "JC16\n", "JC11\n", "JC11S\n",
                                         "JP11\n", "JP20\n", "JP21\n", "NH08\n", "JP24\n", "RMZ2\n"};
    static const char *const styles[] = {"off", "spiral", "pitch_echo", "slip_roll", "dub_echo", "space"};
    for (unsigned e = 0; e < sizeof engine_builds / sizeof *engine_builds; ++e) {
        select_build(&engine_builds[e]);
        for (unsigned b = 0; b < sizeof boards / sizeof *boards; ++b) {
            for (unsigned st = 0; st < sizeof styles / sizeof *styles; ++st) {
                char text[160];
                snprintf(text, sizeof text,
                         "upfader_echo=1\npioneer_fx=%s\nfx_time_mode=ms\nfx_time_ms=250\nhifi_output=1\n",
                         styles[st]);
                write_file(board_path, boards[b]);
                write_file(conf_path, text);
                lim_poll_once();
                assert(__atomic_load_n(&pfx_time_ms, __ATOMIC_ACQUIRE) == 250);
                for (unsigned n = 0; n < 256; ++n) {
                    float dry = 0.2f * sinf((float)n * 0.07f), l, r;
                    const float *in[] = {&dry, &dry}; float *out[] = {&l, &r};
                    assert(hook_master_output(NULL, NULL, 2, in, 2, out, 1) == 7);
                    assert(l == dry && r == dry);
                }
            }
        }
    }
    unlink(board_path);
    unlink(conf_path);
    rmdir(dir);
    puts("master inert for upfader_echo/pioneer_fx/hifi_output across all 5.4.0 builds & boards: PASS");
}
int main(void) {
    dsp_originals[DSP_MASTER] = (void *)copy_input;
    test_master_inert_for_fx_settings();
    puts("test_ms_master_hook PASS");
    return 0;
}
