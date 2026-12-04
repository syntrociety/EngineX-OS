# Local build-host container

A Docker stand-in for the build host in [`release-workflow.md`](../../.claude/rules/release-workflow.md)
(section 2), for contributors who do not have it. Debian trixie arm64 like the build host: its armhf
GCC 14.2 rebuilds the committed `libengine-ui-hook.so` and `libedisksd-hook.so` byte for byte (the
check in `tests/test_rootfs_overlay.sh`), `gcc-13-arm-linux-gnueabihf` builds `hfsplusx.ko`, Go 1.27.1
is in `/etc/profile.d/buildtools.sh`, plus `debugfs`, `systemd-analyze`, `qemu-user` without binfmt,
cmake/meson for `apfs-fuse` and `lklfuse`, and Node, NumPy and SciPy for the Python suites.

```sh
sh tools/buildhost/run.sh 'go test -race ./...'
sh tools/buildhost/run.sh 'bash tests/test_rootfs_overlay.sh'
sh tools/buildhost/run.sh 'cd tools/edisksd-hook && gcc -O1 -g -Wall -Wextra -Werror -o /tmp/t test_edisksd_hook.c -ldl -lpthread && cd /tmp && ./t && unshare -m ./t --mounts'
```

The checkout is mounted at `/src`. The named volume `enginex-buildhost-work` at `/work` holds
firmware, build outputs and caches (`HFSPLUSX_CACHE`, Go caches): never write them into the
worktree; `TMPDIR` points there too, because `build-release.sh` keeps three 500 MB root file systems
in its work directory and a memory-backed `/tmp` runs a default 8 GB Docker VM out of memory. `/tmp`
itself is a small tmpfs (see below). The container is privileged because the hook `--mounts`
tests, the release gate (`unshare` + `chroot`) and FUSE mount things.

Official 5.3.0 images for `build-release.sh` come from the URLs and SHA-256 values in
`cmd/enginex-installer/restore_stock.go`; the previous build for the gate comes from the
GitHub Release. Tests that read the firmware lab (the qrc trees and Engine binaries of `<firmware-lab>`,
the JC11S rootfs) fail here unless you provide those fixtures.

## What it is not

On an ARM machine with 32-bit EL0 the decks' armhf code runs natively. On Apple Silicon (no
AArch32) it runs through the container runtime's `qemu-arm` binfmt handler, so:

- **Directory offsets**: the host kernel takes an emulated 32-bit program for a 64-bit one and
  hands it 64-bit ext4/overlayfs hash offsets; 32-bit `readdir` then stops early with `EOVERFLOW`.
  `/tmp` is a tmpfs, whose offsets are small, so tests that create their tree there are fine.
- **Mount ids**: qemu-user does not carry `statx`'s `stx_mnt_id`, so `mount_id()` is always 0 and
  the armhf `test_edisksd_hook --mounts` run cannot pass. Run `--mounts` natively (arm64) and under
  ASan here; the armhf `--mounts` run still needs a host with 32-bit EL0.
- **Static test binaries** that rely on `dlsym(RTLD_NEXT)` (the hook tests) must be linked
  dynamically; the armhf glibc is installed for that.
- Engine starts slower under emulation than natively, as on the old x86 host.

A release still goes through the build host, the private signing key and the real-deck checks.
