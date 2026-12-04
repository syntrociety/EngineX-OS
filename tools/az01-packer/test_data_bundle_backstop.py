import hashlib
import importlib.util
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

PACKER_DIR = Path(__file__).resolve().parent


def load_packer():
    spec = importlib.util.spec_from_file_location("build_data_bundle", PACKER_DIR / "build-data-bundle.py")
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


bdb = load_packer()


def fake_elf(e_machine=183):
    b = bytearray(64)
    b[0:4] = b"\x7fELF"
    b[18] = e_machine
    return bytes(b)


class DataBundleBackstopTest(unittest.TestCase):
    def setUp(self):
        self._td = tempfile.TemporaryDirectory()
        self.tmp = Path(self._td.name)
        self.bin_dir = self.tmp / "tools"
        self.bin_dir.mkdir()
        # Provide minimal PATH with non-failing systemctl/pkill stubs and real POSIX utilities.
        for cmd in ("systemctl", "systemd-run", "pkill", "killall", "mount", "umount"):
            p = self.bin_dir / cmd
            p.write_text("#!/bin/sh\nexit 0\n")
            p.chmod(0o755)
        # Keep existing system PATH behind our stubs.
        self.env = {
            **os.environ,
            "PATH": f"{self.bin_dir}:{os.environ.get('PATH', '/usr/bin:/bin')}",
        }

    def tearDown(self):
        self._td.cleanup()

    def build_bundle(self):
        src_bin = self.tmp / "in"
        src_bin.mkdir()
        suite = src_bin / "enginex-suite"
        suite.write_bytes(fake_elf() + b"suite")
        hook = src_bin / "libengine-ui-hook.so"
        hook.write_bytes(fake_elf() + b"hook")
        ui_tar = src_bin / "ui-packs.tar"
        import tarfile

        with tarfile.open(ui_tar, "w") as tf:
            info = tarfile.TarInfo("packs/en/Main.qml")
            data = b"Item {}\n"
            info.size = len(data)
            tf.addfile(info, __import__("io").BytesIO(data))
            tf.add(ui_tar.parent, arcname="icons", recursive=False)
        out = self.tmp / "out"
        res = subprocess.run(
            [
                sys.executable,
                str(PACKER_DIR / "build-data-bundle.py"),
                "5.3.0.5",
                "--prefix",
                "SYSTEMONE",
                "--suite",
                str(suite),
                "--hook",
                str(hook),
                "--ui-packs",
                str(ui_tar),
                "--out",
                str(out),
            ],
            capture_output=True,
            text=True,
            check=True,
        )
        tar_path = out / "SYSTEMONE-5.3.0.5-EngineX-OS-Data-Bundle.tar.gz"
        ext = self.tmp / "ext"
        ext.mkdir()
        with tarfile.open(tar_path, "r:gz") as tf:
            tf.extractall(ext)
        return next(ext.iterdir()), out

    def write_low_df_shim(self, avail_kib="1024"):
        df_bin = self.bin_dir / "df"
        df_bin.write_text(
            "#!/bin/sh\n"
            "printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\\n'\n"
            f"printf '/dev/loop0 60000 58976 {avail_kib} 98%% /data\\n'\n"
        )
        df_bin.chmod(0o755)

    def test_backstop_reclaims_rebuildable_files_without_touching_user_or_settings(self):
        bundle, _ = self.build_bundle()
        root = self.tmp / "deck"
        dest = root / "enginex"
        alsa = root / "alsa"
        install_env = {**self.env, "ENGINEX_CUSTOM": str(dest), "ENGINEX_ALSA_OVERLAY": str(alsa)}
        res = subprocess.run(["sh", str(bundle / "install.sh")], env=install_env, capture_output=True, text=True)
        self.assertEqual(res.returncode, 0, res.stderr)

        # Populate rebuildable bloat, user files, symlinks, and a mountinfo entry.
        (dest / "ui/qml-cache").mkdir(parents=True)
        (dest / "ui/qml-cache/cached.qmlc").write_bytes(b"qml")
        (dest / "cache/browse-v1").mkdir(parents=True)
        (dest / "cache/browse-v1/idx.db").write_bytes(b"idx")
        (dest / "ui/.settings-stale").write_text("stale")
        (dest / ".ota-partial").mkdir()
        (dest / ".ota-partial/tmp.tar").write_bytes(b"ota")
        (dest / "Stream").mkdir()
        (dest / "Stream/123456.flac").write_bytes(b"cached-stream")
        (dest / "Stream/custom-track.flac").write_bytes(b"keep-non-evictable")
        (dest / "Stream/.part-1").write_bytes(b"part")
        (dest / "logs").mkdir()
        for idx, day in enumerate(("01", "02", "03", "04")):
            f = dest / f"logs/EngineX-boot-report-202601{day}T000000.000000000Z.txt"
            f.write_text(f"report {idx}")
            os.utime(f, (1000 + idx, 1000 + idx))
        (dest / "ui/boot-report-latest").write_text("EngineX-boot-report-20260101T000000.000000000Z.txt\n")
        (dest / "ui/settings.conf").write_text("lang=zh-Hans\n")
        (dest / "state").mkdir(exist_ok=True)
        (dest / "state/user.json").write_text("{}\n")
        (root / "downloads").mkdir()
        (root / "downloads/keep.flac").write_bytes(b"user-dl")
        (dest / "ui/mounted-cache").mkdir()

        # Simulate a mount point at ui/mounted-cache so reap_path never crosses it.
        mountinfo = self.tmp / "mountinfo"
        mountinfo.write_text(
            f"10 1 7:0 / {root} rw,relatime - ext4 /dev/loop0 rw\n"
            f"11 10 0:99 / {dest / 'ui/mounted-cache'} rw,relatime - tmpfs tmpfs rw\n"
        )
        (dest / "ui/mounted-cache/keep.bin").write_bytes(b"mnt")
        (dest / "ui/qml-symlink").symlink_to(root / "downloads/keep.flac")

        # Make /data report < 16 MiB free, and block StreamingAccounts temp write with a directory collision.
        self.write_low_df_shim("512")
        accounts = self.tmp / "StreamingAccounts.json"
        accounts.write_text("{}\n")
        (self.tmp / "StreamingAccounts.json.tmp").mkdir()

        run_dir = self.tmp / "run"
        (run_dir / "systemd/system").mkdir(parents=True)
        ba = self.tmp / "boot-activate.sh"
        ba.write_text(
            (dest / "bundle/boot-activate.sh")
            .read_text()
            .replace("/run/", str(run_dir) + "/")
            .replace("/usr/Engine/Scripts/engine", str(self.tmp / "no-engine-script"))
        )
        res = subprocess.run(
            ["sh", str(ba)],
            env={
                **install_env,
                "ENGINEX_MOUNTINFO": str(mountinfo),
                "ENGINEX_TIMESTAMP_FILE": str(self.tmp / "no-ts"),
                "ENGINEX_CONFIG_DIR": str(self.tmp / "cfg"),
                "ENGINEX_STREAMING_ACCOUNTS": str(accounts),
                "ENGINEX_PRODUCT_CODE_FILE": str(self.tmp / "no-prod"),
                "ENGINEX_SSHD": str(self.tmp / "no-sshd"),
            },
            capture_output=True,
            text=True,
        )
        self.assertEqual(res.returncode, 0, res.stderr)

        # Rebuildable artifacts cleaned.
        self.assertFalse((dest / "ui/qml-cache").exists())
        self.assertFalse((dest / "cache/browse-v1").exists())
        self.assertFalse((dest / "ui/.settings-stale").exists())
        self.assertFalse((dest / ".ota-partial").exists())
        self.assertFalse((dest / "Stream/123456.flac").exists())
        self.assertFalse((dest / "Stream/.part-1").exists())
        # Old boot reports beyond newest 2 dropped except latest marker target; newest 2 kept.
        self.assertTrue((dest / "logs/EngineX-boot-report-20260101T000000.000000000Z.txt").exists())
        self.assertFalse((dest / "logs/EngineX-boot-report-20260102T000000.000000000Z.txt").exists())
        self.assertTrue((dest / "logs/EngineX-boot-report-20260103T000000.000000000Z.txt").exists())
        self.assertTrue((dest / "logs/EngineX-boot-report-20260104T000000.000000000Z.txt").exists())

        # Settings, user state, symlinks, non-evictable files, and mount points untouched.
        self.assertEqual((dest / "ui/settings.conf").read_text(), "lang=zh-Hans\n")
        self.assertEqual((dest / "state/user.json").read_text(), "{}\n")
        self.assertEqual((dest / "Stream/custom-track.flac").read_bytes(), b"keep-non-evictable")
        self.assertEqual((root / "downloads/keep.flac").read_bytes(), b"user-dl")
        self.assertTrue((dest / "ui/qml-symlink").is_symlink())
        self.assertTrue((dest / "ui/mounted-cache/keep.bin").exists())

    def test_install_from_img_stages_in_tmp_when_data_is_full_and_reclaims_bloat(self):
        bundle, out = self.build_bundle()
        img = next(out.glob("SYSTEMONE-*-Update.img"))
        root = self.tmp / "deck-img"
        dest = root / "enginex"
        alsa = root / "alsa"
        (dest / "ui/qml-cache").mkdir(parents=True)
        (dest / "ui/qml-cache/old.qmlc").write_bytes(b"old")
        mountinfo = self.tmp / "mountinfo-img"
        mountinfo.write_text(f"10 1 7:0 / {root} rw,relatime - ext4 /dev/loop0 rw\n")

        # Return 1024 KiB on $dest, 102400 KiB on /tmp so .img unpack falls back to /tmp.
        df_bin = self.bin_dir / "df"
        df_bin.write_text(
            "#!/bin/sh\n"
            'printf "Filesystem 1024-blocks Used Available Capacity Mounted on\\n"\n'
            'if [ "${2:-}" = /tmp ]; then printf "tmpfs 200000 1000 102400 1%% /tmp\\n"; '
            'else printf "/dev/loop0 60000 58976 1024 98%% /data\\n"; fi\n'
        )
        df_bin.chmod(0o755)
        res = subprocess.run(
            ["sh", str(bundle / "install.sh"), str(img)],
            env={
                **self.env,
                "ENGINEX_CUSTOM": str(dest),
                "ENGINEX_ALSA_OVERLAY": str(alsa),
                "ENGINEX_MOUNTINFO": str(mountinfo),
            },
            capture_output=True,
            text=True,
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertFalse((dest / "ui/qml-cache").exists())
        self.assertEqual((dest / "version.txt").read_text().strip(), "5.3.0.5")

    def test_install_with_under_16mib_left_after_unpack_preserves_running_workdir(self):
        bundle, out = self.build_bundle()
        img = next(out.glob("SYSTEMONE-*-Update.img"))

        # 1. Reproducer for #244 F1: df reports 60000 KiB before unpack, then 4096 KiB (< 16 MiB) once .img-install.* exists.
        root = self.tmp / "deck-f1-img"
        dest = root / "enginex"
        alsa = root / "alsa"
        (dest / "ui/qml-cache").mkdir(parents=True)
        (dest / "ui/qml-cache/stale.qmlc").write_bytes(b"qml")
        (dest / ".img-install.dead" / "sub").mkdir(parents=True)
        (dest / ".img-install.dead/sub/old.bin").write_bytes(b"dead")
        mountinfo = self.tmp / "mountinfo-f1-img"
        mountinfo.write_text(f"10 1 7:0 / {root} rw,relatime - ext4 /dev/loop0 rw\n")

        df_bin = self.bin_dir / "df"
        df_bin.write_text(
            "#!/bin/sh\n"
            'printf "Filesystem 1024-blocks Used Available Capacity Mounted on\\n"\n'
            f'if ls -d "{dest}"/.img-install.* >/dev/null 2>&1; then\n'
            '  for p in "' + str(dest) + '"/.img-install.*; do\n'
            '    if [ "$(basename "$p")" != ".img-install.dead" ]; then\n'
            '      printf "/dev/loop0 60000 55904 4096 93%% /data\\n"; exit 0\n'
            "    fi\n"
            "  done\n"
            "fi\n"
            'printf "/dev/loop0 60000 0 60000 0%% /data\\n"\n'
        )
        df_bin.chmod(0o755)
        res = subprocess.run(
            ["sh", str(bundle / "install.sh"), str(img)],
            env={
                **self.env,
                "ENGINEX_CUSTOM": str(dest),
                "ENGINEX_ALSA_OVERLAY": str(alsa),
                "ENGINEX_MOUNTINFO": str(mountinfo),
            },
            capture_output=True,
            text=True,
        )
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertEqual((dest / "version.txt").read_text().strip(), "5.3.0.5")
        self.assertFalse((dest / "ui/qml-cache").exists())
        self.assertFalse((dest / ".img-install.dead").exists())
        self.assertEqual(list(dest.glob(".img-install.*")), [])

        # 2. On-screen USB update path: install.sh running out of $dest/.ota-img.live123/<Top>/ with < 16 MiB free.
        root2 = self.tmp / "deck-f1-ota"
        dest2 = root2 / "enginex"
        alsa2 = root2 / "alsa"
        live_top = dest2 / ".ota-img.live123" / bundle.name
        shutil.copytree(bundle, live_top)
        (dest2 / "ui/qml-cache").mkdir(parents=True)
        (dest2 / "ui/qml-cache/stale.qmlc").write_bytes(b"qml")
        (dest2 / ".ota-img.dead456").mkdir(parents=True)
        (dest2 / ".ota-img.dead456/leftover").write_bytes(b"stale")
        (dest2 / ".ota-bundle-dead789").mkdir(parents=True)
        (dest2 / ".ota-bundle-dead789/leftover").write_bytes(b"stale")
        mountinfo2 = self.tmp / "mountinfo-f1-ota"
        mountinfo2.write_text(f"10 1 7:0 / {root2} rw,relatime - ext4 /dev/loop0 rw\n")
        self.write_low_df_shim("4096")
        res2 = subprocess.run(
            ["sh", str(live_top / "install.sh")],
            env={
                **self.env,
                "ENGINEX_CUSTOM": str(dest2),
                "ENGINEX_ALSA_OVERLAY": str(alsa2),
                "ENGINEX_MOUNTINFO": str(mountinfo2),
            },
            capture_output=True,
            text=True,
        )
        self.assertEqual(res2.returncode, 0, res2.stderr)
        self.assertEqual((dest2 / "version.txt").read_text().strip(), "5.3.0.5")
        self.assertTrue((live_top / "install.sh").exists())
        self.assertFalse((dest2 / ".ota-img.dead456").exists())
        self.assertFalse((dest2 / ".ota-bundle-dead789").exists())
        self.assertFalse((dest2 / "ui/qml-cache").exists())


if __name__ == "__main__":
    unittest.main()
