# SC5000 storage and RK3288 runtime overlay

This tree is merged into the unpacked Engine OS 5.0.4 rootfs by the firmware
packaging workflow. It does not change the build host. Kernel artifacts and
`fsck.hfsplus` come from [kernel-modules](../kernel-modules/README.md).

## Storage lifecycle

Engine OS mounts removable media through `edisksd`, and Engine follows edisksd
over D-Bus (`/io/github/inmusicdev/edisksd/dev/<dev>`). A second mounter races
that state machine, so this tree never mounts, checks or writes block devices.
`udev` starts `enginex-storage@<dev>.service` after blkid probing; the worker
waits for edisksd's mountpoint and then:

logs the result. It does not write databases.

`edisksd` runs with `/etc/enginex/libedisksd-hook.so` preloaded (source and
`build.sh` in `tools/edisksd-hook`). edisksd answers Engine's Mount call only
after `mnt_context_mount()` returns, but its mount-table monitor announces the
mountpoint (`Mountpoints` changed) as soon as the kernel mount exists, while the
hook is still running (#182). So the hook first mounts the volume in a private
mount namespace of a forked child and does the work below there; only then does
it make the real mount, which Engine sees with the library already in place:

1. read-only HFS+ with `PIONEER/` or `.PIONEER/` gets a writable view on
   `<mount>/Engine Library`, kept in `/data/enginex/hfs-libraries/<volume id>`
   (pre-5.3.0.5 caches are preserved by the one-time data migration).
   Only `Engine Library/Database2` is copied there; everything else in the
   stick's `Engine Library` (Engine DJ's `Music/`) is bound read-only from the
   stick. Two generations per stick are kept, and a seed leaves 512 MiB free on
   `/data` (unused libraries of other sticks go first, least recently used);
2. `rb-bridge --mount-path <mount>` converts the export;
3. `engine-guardian --heal-mount <mount> --data-only` repairs table data of a
   stick with `Engine Library/Database2/m.db` and no export. It runs only here,
   never after the real mount, where it would be a second writer on a database
   Engine is opening; a heal that runs out of its window is skipped on later
   inserts until reboot or until `m.db` changes size.

The steps share a 20 s budget (3 s of it kept for the real mount). An unfinished
import is killed and rolled back, so a library too large to convert in that time
stays unconverted; that export is then not tried again until it changes or the
player restarts, so later inserts are not held for the whole budget.

Nothing may write these databases once Engine has attached. Concurrent writers
produced `SQLITE_CORRUPT` and index damage on real media, and Engine then deleted
`m.db`. So `rb-bridge --watch` and `engine-guardian --watch` exit at once (the
player's base `/etc` still enables both from older images),
`engine-guardian.service` is not enabled, `rb-bridge.service` runs only
`--prolink` (receives Pro DJ Link, writes no database), and hook repairs do not alter
Engine's views or triggers, which Engine compares on attach.

HFS+ was read-only before 5.3.0.5. On the 6.6.119 RT kernel `hfsplus.ko` hits
`kernel BUG at mm/highmem.c:553` (`hfsplus_mkdir`) on the first write; with
`panic_on_oops=1` the player reboots, and the interrupted write corrupted a
catalog node on real media. So `/etc/edisksd/main.conf` still has no
`[hfsplus] force` option: the edisksd hook mounts HFS+ read-write only through
each model's approved route (Gen-1 `hfsplusx.ko`, Gen-2 `lklfuse`, AZ04's
stock `hfsplus`), and only after the player's `fsck.hfsplus -n -f` passes and
the journal is empty. A volume whose only fault is a clear unmounted bit (a
stick pulled while read-write) is then marked clean with the 8 header bytes
`fsck.hfsplus -y` would write; any other dirty state stays read-only.
OverlayFS refuses HFS+ as a lower layer (case-insensitive dentry ops), so a
read-only stick's library changes live on the player (the view above) and are
carried back onto the stick at its next writable mount.

The scripts are POSIX `sh`: the stock rootfs has BusyBox ash, no bash and no
`xz` (BusyBox `xzcat` unpacks `enginex-suite.xz`).

## CPU and I/O policy

| Work | CPUs | Mechanism |
| --- | --- | --- |
| IRQs, IRQ threads, Engine's threads, unbound workqueues | as stock sets them | none (#298) |
| Bridge, stream-sync, ssh/sshd and mount workers | 3 | service CPUAffinity, background slice |

The background slice has `AllowedCPUs=3`, `CPUWeight=10`, `IOWeight=10`.
No unit uses the Engine slice (`AllowedCPUs=0-2`); Engine keeps stock placement.
Use cgroup v2 with cpuset/cpu/io controllers for these limits; weights depend
on controller and device support. Affinity also works without weight support.
These settings do not reserve CPU0 against every stock daemon or unmovable
kernel interrupt, and do not replace a verified RT kernel/boot policy.

`enginex-perf-tune` sets CPU0-3 to `ondemand` with a 1.2 GHz minimum (lower
clocks caused ALSA xruns), `up_threshold` 50 and `sampling_down_factor` 10, and the `ffa30000.gpu`
devfreq to `simple_ondemand` from 300 MHz (its lowest clock on battery or above 85 C). It writes sysctl
values (swappiness 10, dirty background 5, dirty ratio 15, file-max 1048576),
and selects `mq-deadline`, otherwise `none`, when advertised, except on devices
where Engine already chose `bfq`. USB and SD devices read ahead 1 MiB (LC003), and USB/SATA
autosuspend and link power saving are off (CF018/CF001/LC001). IRQs, IRQ threads, Engine's
threads and the workqueue mask are left as stock sets them: Engine pins one RT audio thread and
one stream decoder per core, and moving them made a playing deck stutter while another loaded (#298).

The service runs at boot and after each Engine start, because Engine's setup
script sets the GPU back to `performance`. Missing,
read-only or disappearing knobs are nonfatal. Enable
symlinks for discovery and tuning are included in this tree.

## Dependencies and validation

Runtime: BusyBox sh, systemd/udev, util-linux findmnt/flock and
edisksd from the stock image. Stock kernel exFAT/NTFS3 and
SD filesystem support must also be present. The internal cache must have
enough persistent free space and OverlayFS-compatible xattrs/d_type.

From the repository root:

```bash
set -o pipefail
bash -n kernel-modules/build_modules.sh rootfs-overlay/usr/local/bin/enginex-storage-mount rootfs-overlay/usr/local/bin/enginex-perf-tune | cut -c1-200 | head -40
bash tests/test_rootfs_overlay.sh | cut -c1-200 | head -40
```

Tests use private command/sysfs/procfs fixtures inside the worktree. They do
not mount filesystems, write real sysctls, alter host services or require root.
They cover branch selection, mount options/order, persistent caches, rollback,
bridge errors/timeouts, device safety, clock/IRQ/thread tuning, repeat runs,
and missing facilities. They do not establish real hardware latency, driver
ABI compatibility, journal repair correctness, or stock Engine notification.
Complete those checks in QEngine and then on disposable device/media before
packaging a production image. No UI, bootloader or MCU firmware is modified.
