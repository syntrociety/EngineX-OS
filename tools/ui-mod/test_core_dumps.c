// Engine's core dumps (crash-1130): stock Engine calls prctl(PR_SET_DUMPABLE, 0) at every start, so a crash leaves
// no core. While the stock handler's switch <data>/coredumps.enabled exists, the hook keeps it dumpable; without it
// Engine's request stands, and other prctl calls pass through.
// Build and run on the build host, natively and as armhf:
//   gcc -std=gnu11 -O2 -Wall -Wextra -o /tmp/tcd tools/ui-mod/test_core_dumps.c -ldl -lpthread && /tmp/tcd
//   arm-linux-gnueabihf-gcc -std=gnu11 -O2 -Wall -Wextra -o /tmp/tcd-arm tools/ui-mod/test_core_dumps.c -ldl -lpthread && /tmp/tcd-arm
#define ENGINE_UI_HOOK_TEST
int hook_test_engine;
#include "engine_ui_hook.c"
#include <assert.h>

static int dumpable_after(int ask) {
    assert(prctl(PR_SET_DUMPABLE, ask, 0, 0, 0) == 0);
    return prctl(PR_GET_DUMPABLE, 0, 0, 0, 0);
}

int main(void) {
    char dir[] = "/tmp/core-dumps-XXXXXX", flag[64];
    assert(mkdtemp(dir));
    setenv("ENGINEX_TEST_DATA_ROOT", dir, 1);
    snprintf(flag, sizeof flag, "%s/coredumps.enabled", dir);

    assert(dumpable_after(0) == 0); // no switch: Engine's "Core Dump disabled" stands
    assert(dumpable_after(1) == 1);

    FILE *f = fopen(flag, "w");
    assert(f);
    fclose(f);
    assert(dumpable_after(0) == 1); // the switch is on: Engine stays dumpable, so a crash leaves a core
    assert(dumpable_after(1) == 1);

    assert(unlink(flag) == 0);
    assert(dumpable_after(0) == 0); // switched off again: stock

    char name[16] = "";
    assert(prctl(PR_SET_NAME, "crash-1130", 0, 0, 0) == 0); // other options pass through the wrapper
    assert(prctl(PR_GET_NAME, name, 0, 0, 0) == 0 && !strcmp(name, "crash-1130"));
    assert(rmdir(dir) == 0);
    printf("core dumps: PASS\n");
    return 0;
}
