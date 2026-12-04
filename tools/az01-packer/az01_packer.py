#!/usr/bin/env python3
"""Offline AZ01 wire-v1 packer. No mounts, device writes, flashing or MCU updates.

Only the inspected unsigned AZ01 layout is writable. FIT, unknown versions,
unknown records, trailing data and signed layouts fail closed.
"""
import argparse
import sys
sys.path.insert(0, str(__import__("pathlib").Path(__file__).resolve().parent))
import legacy_names as legacy
import base64
import hashlib
import json
import lzma
import os
from pathlib import Path, PurePosixPath
import re
import secrets
import shutil
import stat
import struct
import subprocess
import tempfile


class SafetyError(ValueError):
    pass


def require(ok, message):
    if not ok:
        raise SafetyError(message)


def safe_path(path):
    require(isinstance(path, str) and path.startswith('/') and path != '/',
            'expected an absolute non-root path')
    require(not any(c in path for c in '\\"\n\r\x00') and
            all(ord(c) >= 32 for c in path), 'unsafe path characters')
    require(all(p not in ('', '.', '..') for p in path.split('/')[1:]),
            'non-canonical path')
    return path


def protected(path):
    p = path.lower()
    return (p == '/boot' or p.startswith('/boot/') or
            p == '/usr/engine/firmware' or p.startswith('/usr/engine/firmware/') or
            any(re.fullmatch(r'(?:u-?boot.*|spl(?:[._-].*)?|env(?:[._-].*)?|.*\.env|'
                             r'idbloader(?:[._-].*)?|mlo|trust\.(?:img|bin))', part)
                for part in p.split('/')))


def writable(path):
    safe_path(path)
    require(not protected(path), 'protected bootloader/MCU path: ' + path)


class Reader:
    def __init__(self, data, pos=0):
        self.data, self.pos = data, pos

    def take(self, n):
        require(0 <= n <= len(self.data) - self.pos, 'truncated container')
        value = self.data[self.pos:self.pos+n]
        self.pos += n
        return value

    def u32(self):
        return struct.unpack('<I', self.take(4))[0]

    def string(self):
        n = self.u32()
        require(n <= 4096, 'oversized string')
        value = self.take(n)
        require(self.take(1) == b'\0', 'missing string terminator')
        require(not any(self.take((-(n+1)) % 4)), 'nonzero string padding')
        try:
            return value.decode('ascii')
        except UnicodeDecodeError as exc:
            raise SafetyError('non-ASCII container string') from exc


# Device-tree compatible strings of the 5.0.4 AZ01 wire-v1 images and the products
# they name (#32). A container keeps its own list: a package is only ever built
# from the official image of the same model group, never retargeted.
MODELS = {
    'inmusic,jp07': ('JP07', 'SC5000'),
    'inmusic,jp08': ('JP08', 'SC5000M'),
    'inmusic,jp11': ('JP11', 'PRIME GO'),
    'inmusic,jp13': ('JP13', 'SC6000'),
    'inmusic,jp14': ('JP14', 'SC6000M'),
    'inmusic,jc11': ('JC11', 'PRIME 4'),
    'inmusic,jc16': ('JC16', 'PRIME 2'),
    'inmusic,nh08': ('NH08', 'MIXSTREAM PRO'),
}
# Official 5.0.4 images come in three AZ01 groups, byte-identical within a group
# and all carrying the same Engine build (af073865...): SC5000/SC5000M/PRIME GO,
# SC6000/SC6000M, PRIME 4/PRIME 2/MIXSTREAM PRO. SC LIVE 2 is AZ0x (signed).


def models_of(compatible):
    return [dict(code=MODELS[c][0], name=MODELS[c][1]) for c in compatible if c in MODELS]


class Image:
    EOF = b'EOF\0' + struct.pack('<IQ', 16, 0)

    def __init__(self, data):
        self.data = data
        r = Reader(data)
        magic = r.take(4)
        # SC LIVE 2 ships AZ0x, a signed container (key record "denon-1"). A
        # modified image would fail the deck's signature check (#32).
        require(magic != b'AZ0x', 'AZ0x (SC LIVE 2) is a signed container; this tool cannot sign a modified image')
        require(magic == b'AZ01', 'not AZ01 (FIT/4.x is read-only research only)')
        self.version, self.table = r.u32(), r.u32()
        require(self.version == 1, 'unsupported AZ01 wire version; refuse signed/unknown layout')
        self.build = r.string()
        count = r.u32()
        require(1 <= count <= 32, 'invalid compatibility count')
        self.compatible = [r.string() for _ in range(count)]
        count = r.u32()
        require(1 <= count <= 32, 'invalid USB device count')
        self.usb_devices = [r.u32() for _ in range(count)]
        self.description = r.string()
        require(r.pos == self.table, 'unrecognized header extensions')
        self.models = models_of(self.compatible)
        require(self.models, 'no supported model in compatible list: ' + ', '.join(self.compatible))
        self.parts = []
        for i, name in enumerate(('splash', 'recoverysplash', 'rootfs')):
            entry = r.pos
            require(r.take(8) == (b'PARTP\0\0\0' if i == 0 else
                                    b'PARTX\0\0\0' if i == 1 else b'PARTL\0\0\0'),
                    'unexpected partition record/order (bootloader partitions forbidden)')
            size = struct.unpack('<Q', r.take(8))[0]
            actual_name = r.string()
            require(actual_name == name, 'unexpected/protected partition: ' + actual_name)
            comp = r.string()
            require(comp == ('xz' if name == 'rootfs' else 'none'),
                    'unsupported partition compression')
            require(r.u32() == 1 and r.string() == 'sha1' and r.u32() == 20,
                    'unsupported hash/signature layout')
            digest_at = r.pos
            digest = r.take(20)
            offset = r.pos
            payload = r.take(size)
            require(hashlib.sha1(payload).digest() == digest, 'SHA-1 mismatch: ' + name)
            self.parts.append(dict(name=name, compression=comp, entry=entry,
                                   offset=offset, size=size, digest_at=digest_at,
                                   sha1=digest.hex()))
        self.end = r.pos
        # SC6000 and PRIME 4 images pad the last record with zeros to 8 bytes
        # before EOF; SC5000 images happen to end aligned (#32).
        pad = (-r.pos) % 8
        if pad and data[r.pos:r.pos+pad] == bytes(pad) and data[r.pos+pad:r.pos+pad+4] == b'EOF\0':
            r.take(pad)
        self.aligned = r.pos % 8 == 0
        require(r.take(16) == self.EOF and r.pos == len(data),
                'unexpected EOF/trailer/signature')

    def payload(self, name='rootfs'):
        p = next(p for p in self.parts if p['name'] == name)
        return self.data[p['offset']:p['offset']+p['size']]

    def info(self):
        return dict(magic='AZ01', wire_version=self.version, build=self.build,
                    compatible=self.compatible, models=self.models, usb_devices=self.usb_devices,
                    description=self.description,
                    table_offset=self.table, file_size=len(self.data),
                    sha256=hashlib.sha256(self.data).hexdigest(),
                    partitions=self.parts, eof_offset=self.end, verified=True)

    def replace_partition(self, name, payload):
        require(name in ('splash', 'recoverysplash', 'rootfs'),
                'unsupported partition for replacement: ' + str(name))
        if name in ('splash', 'recoverysplash'):
            require(len(payload) == 4096000,
                    f'{name} payload must be exactly 4096000 bytes uncompressed')
            require(not payload.startswith(b'\xfd7zXZ\0'),
                    f'{name} must be uncompressed')
        p = next((p for p in self.parts if p['name'] == name), None)
        require(p is not None, 'partition not found: ' + str(name))
        result = bytearray(self.data[:p['offset']])
        struct.pack_into('<Q', result, p['entry'] + 8, len(payload))
        result[p['digest_at']:p['digest_at'] + 20] = hashlib.sha1(payload).digest()
        result.extend(payload)
        if p == self.parts[-1]:
            if self.aligned:
                result.extend(bytes((-len(result)) % 8))
            result.extend(self.EOF)
        else:
            result.extend(self.data[p['offset'] + p['size']:])
        Image(bytes(result))
        return bytes(result)

    def replace_rootfs(self, payload):
        return self.replace_partition('rootfs', payload)


MAX_ROOTFS = 2 * 1024**3

# A patched 1st-gen rootfs is grown to this size (release builds, patch-rootfs --grow). The stock
# 5.3.0 file systems use about 463 600 KiB of a partition that holds at least the 5.0.4 rootfs
# inMusic shipped for the same boards (SC5000 group 504 076 KiB, SC6000 504 278, PRIME 4 503 937;
# 5.0.4 and 5.3.0 carry the same board device trees); a JP07 deck's partition measures
# 512 000 KiB. The stock updater (libaz01-prog) refuses only data that does not fit the partition.
# What EngineX adds left the stock size 4 MiB free, under the ext4 driver's reserve: no mounted copy
# could take a single new file (5.3.0.5 RC). 61 whole block groups of the stock geometry (1 KiB
# blocks, 8192 per group): resize2fs drops a last group too small for its own metadata.
GEN1_ROOTFS_KIB = 499712
# Room a grown rootfs keeps beyond that reserve, or the build stops: a mounted copy (release gate,
# nspawn boot) adds files there, and the next releases grow.
GEN1_MIN_FREE_KIB = 16384
GEN1_MIN_FREE_INODES = 4096
# Superblock fields a growth changes; every other geometry field stays the stock one.
GROWN_FIELDS = ('image_size', 'inode_count', 'block_count_lo', 'block_count_hi')


def ext4_reserve_blocks(blocks, block_size, cluster_size):
    """Blocks Linux's ext4 driver (also the one that mounts ext2) keeps back from every writer,
    root included: min(2 % of the clusters, 4096 clusters), as ext4_calculate_resv_clusters."""
    return min(blocks // (cluster_size // block_size) // 50, 4096) * (cluster_size // block_size)


def compress_rootfs(data, original_payload):
    require(original_payload[:6] == b'\xfd7zXZ\0' and len(original_payload) >= 12,
            'original rootfs is not XZ')
    check = original_payload[7] & 15
    require(check in (lzma.CHECK_CRC32, lzma.CHECK_CRC64, lzma.CHECK_SHA256) and
            lzma.is_check_supported(check), 'unsupported original XZ integrity check')
    # The inspected 5.0.4 stream uses LZMA2 with an 8 MiB dictionary (preset 6)
    # and CRC32, unlike 4.3.4's CRC64. Preserve the actual integrity check.
    return lzma.compress(data, format=lzma.FORMAT_XZ, check=check, preset=6)


def inflate(payload, output):
    """Bounded single XZ stream; no concatenated streams or decompression bombs."""
    dec = lzma.LZMADecompressor(format=lzma.FORMAT_XZ, memlimit=256*1024**2)
    size = 0
    for start in range(0, len(payload), 1024**2):
        chunk = payload[start:start+1024**2]
        input_end = start + len(chunk)
        while True:
            block = dec.decompress(chunk, max_length=1024**2)
            size += len(block)
            require(size <= MAX_ROOTFS, 'rootfs exceeds 2 GiB safety limit')
            output.write(block)
            if dec.eof:
                require(not dec.unused_data and input_end == len(payload),
                        'trailing/concatenated XZ streams')
                return
            if dec.needs_input:
                break
            chunk = b''
    raise SafetyError('incomplete XZ stream')


# Windows: the backslash is the path separator there, not a character of a name.
_WINDOWS = os.name == 'nt'


def safe_host_path(path):
    """A host path that can stand in double quotes on a debugfs command line: no quote, no
    control character, and no backslash where that is an ordinary file-name character.
    BH2-A7-1: the backslash was refused everywhere, which is every path on Windows, so the
    installer could not unpack a first-generation image there."""
    text = str(path)
    refused = '"\n\r' if _WINDOWS else '\\"\n\r'
    return not any(c in text for c in refused) and all(ord(c) >= 32 for c in text)


class ExtFS:
    """Offline e2fsprogs access. Never mount or follow guest symlinks."""
    def __init__(self, path):
        self.path = Path(path).resolve()
        require(safe_host_path(self.path), 'unsafe host image path')
        require(self.path.is_file(), 'rootfs must be a regular image file')
        require(2048 <= self.path.stat().st_size <= MAX_ROOTFS,
                'rootfs image outside 2 KiB..2 GiB safety bounds')
        with self.path.open('rb') as f:
            f.seek(1080)
            require(f.read(2) == b'\x53\xef', 'rootfs is not ext2/3/4')

    def cmd(self, command, write=False):
        # Checked here, not in __init__: unpack never runs debugfs, and the installer
        # unpacks on macOS/Windows hosts that have no e2fsprogs.
        require(shutil.which('debugfs'), 'debugfs is required (e2fsprogs)')
        argv = ['debugfs'] + (['-w'] if write else []) + ['-R', command, str(self.path)]
        p = subprocess.run(argv, capture_output=True, text=True)
        # debugfs often returns 0 even when its command failed.
        errors = '\n'.join(p.stderr.splitlines()[1:]).strip()
        require(p.returncode == 0 and not errors,
                f'debugfs command failed: {errors or p.stdout[-1000:]}')
        return p.stdout

    def geometry(self):
        # Firmware boot arguments and partition capacity belong to the stock
        # image. File-level MCU equality alone must not authorize resize/UUID or
        # feature changes to an externally edited filesystem.
        with self.path.open('rb') as f:
            f.seek(1024)
            sb = f.read(1024)
        fields = {
            'inode_count': (0, 4), 'block_count_lo': (4, 4),
            'first_data_block': (20, 4), 'block_and_cluster_sizes': (24, 8),
            'group_geometry': (32, 12), 'revision': (76, 4),
            'first_inode_and_inode_size': (84, 6),
            'features': (92, 12), 'uuid': (104, 16),
            'journal_identity': (208, 24), 'descriptor_size': (254, 2),
            'block_count_hi': (336, 4), 'flex_group_and_checksum_type': (372, 2),
            'checksum_seed': (624, 4),
        }
        return dict(image_size=self.path.stat().st_size,
                    **{name: sb[offset:offset+size].hex()
                       for name, (offset, size) in fields.items()})

    def room(self):
        """Free space the way a mounted copy sees it: free blocks less the ext4 driver's reserve."""
        with self.path.open('rb') as f:
            f.seek(1024)
            sb = f.read(1024)
        word = lambda offset: struct.unpack_from('<I', sb, offset)[0]
        wide = word(96) & 0x80  # INCOMPAT_64BIT: the high halves count
        blocks = word(4) | (word(336) << 32 if wide else 0)
        free = word(12) | (word(344) << 32 if wide else 0)
        block, cluster = 1024 << word(24), 1024 << word(28)
        reserve = ext4_reserve_blocks(blocks, block, cluster)
        return dict(blocks=blocks, block_size=block, free_blocks=free, free_inodes=word(16),
                    reserve_blocks=reserve, usable_kib=max(0, free - reserve) * block // 1024)

    def grow(self, kib):
        """Grow the image file and its file system to kib KiB: never shrink, never past
        GEN1_ROOTFS_KIB, the size every 1st-gen rootfs partition is proven to hold."""
        require(kib * 1024 <= GEN1_ROOTFS_KIB * 1024, f'rootfs growth past {GEN1_ROOTFS_KIB} KiB refused')
        require(kib * 1024 >= self.path.stat().st_size, 'rootfs shrink refused')
        require(shutil.which('resize2fs'), 'resize2fs is required (e2fsprogs)')
        with self.path.open('r+b') as f:
            f.truncate(kib * 1024)
        # -f: the copy has just been checked (check_fs); resize2fs only asks for a fresh e2fsck run.
        p = subprocess.run(['resize2fs', '-f', str(self.path), f'{kib}K'], capture_output=True, text=True)
        require(p.returncode == 0, 'resize2fs failed: ' + (p.stdout + p.stderr)[-1000:])
        room = self.room()
        require(room['blocks'] * room['block_size'] == kib * 1024, f'rootfs did not grow to {kib} KiB')

    def entries(self, path):
        if path != '/':
            safe_path(path)
        result = {}
        for line in self.cmd(f'ls -p "{path}"').splitlines():
            if not line.strip():
                continue
            fields = line.split('/')
            require(len(fields) == 8 and fields[0] == '', 'unrecognized directory listing')
            ino, mode, uid, gid, name, size = fields[1:7]
            if name in ('.', '..') or ino == '0':
                continue
            full = path.rstrip('/') + '/' + name
            # systemd ships literal backslashes in names such as
            # secure\\x2dmedia.mount. Listing those is harmless; writes still use
            # safe_path and refuse such names, as do protected reads.
            require(all(ord(c) >= 32 for c in name) and '"' not in name,
                    'unsupported directory entry characters')
            require(name not in result, 'duplicate directory entry')
            result[name] = (int(ino), int(mode, 8), int(uid), int(gid), size)
        return result

    def walk(self, path='/'):
        for name, meta in self.entries(path).items():
            full = path.rstrip('/') + '/' + name
            yield full, meta
            if stat.S_ISDIR(meta[1]):
                yield from self.walk(full)

    def read(self, path):
        safe_path(path)
        with tempfile.TemporaryDirectory(prefix='az01-read-', dir=self.path.parent) as tmp:
            dest = Path(tmp)/'data'
            self.cmd(f'dump "{path}" "{dest}"')
            require(dest.is_file(), 'could not read ' + path)
            return dest.read_bytes()

    def attributes(self, path):
        # ea_list omits values of long attributes. Read every complete value;
        # comparing names/sizes alone would miss same-length ACL/xattr changes.
        result = {}
        for line in self.cmd(f'ea_list "{path}"').splitlines():
            if not line.strip() or line == 'Extended attributes:':
                continue
            match = re.fullmatch(r'\s+(.+?) \((\d+)\)(?: =.*)?', line)
            require(match is not None, 'unrecognized extended attribute listing')
            name, size = match[1], int(match[2])
            require(size <= 65536 and not any(c in name for c in '\\"\n\r') and
                    all(ord(c) >= 32 for c in name), 'unsupported extended attribute')
            with tempfile.TemporaryDirectory(prefix='az01-ea-', dir=self.path.parent) as tmp:
                dest = Path(tmp)/'value'
                self.cmd(f'ea_get -f "{dest}" "{path}" "{name}"')
                data = dest.read_bytes()
                require(len(data) == size, 'extended attribute size mismatch')
                result[name] = hashlib.sha256(data).hexdigest()
        return result

    def snapshot(self):
        """Content plus identity/metadata for boot, MCU, env and their ancestors."""
        entries = dict(self.walk())
        selected = {p for p in entries if protected(p)}
        for p in list(selected):
            selected.update(str(a) for a in PurePosixPath(p).parents if str(a) != '/')
        result = {}
        for p in sorted(selected):
            meta = entries[p]
            # Directory size/link count may grow when adding an unrelated child.
            identity = meta[:4] if stat.S_ISDIR(meta[1]) else meta
            content = None
            inode_stat = self.cmd(f'stat "{p}"')
            if stat.S_ISREG(meta[1]):
                content = hashlib.sha256(self.read(p)).hexdigest()
            elif stat.S_ISLNK(meta[1]):
                content = inode_stat
            # Protected inodes must also retain flags, link count, times, ACLs
            # and xattrs. Ancestor directory sizes/times/extents may legitimately
            # change when an unrelated child is added; retain their flags/ACLs.
            if protected(p):
                metadata = inode_stat
            else:
                metadata = '\n'.join(re.findall(r'Flags: [^\n]+|File ACL: [^\n]+', inode_stat))
            attrs = self.attributes(p)
            result[p] = (identity, content, metadata, attrs)
        return result

    def ensure_parents(self, path):
        current = '/'
        for name in PurePosixPath(path).parts[1:-1]:
            entries = self.entries(current)
            current = current.rstrip('/') + '/' + name
            writable(current)
            if name not in entries:
                self.cmd(f'mkdir "{current}"', True)
            else:
                require(stat.S_ISDIR(entries[name][1]), 'symlink/non-directory parent: '+current)

    def write(self, path, data, mode=0o644):
        writable(path)
        self.ensure_parents(path)
        parent, name = str(PurePosixPath(path).parent), PurePosixPath(path).name
        existing = self.entries(parent).get(name)
        if existing:
            require(stat.S_ISREG(existing[1]), 'refuse replacing symlink/non-file: '+path)
            s = self.cmd(f'stat "{path}"')
            require(re.search(r'Links:\s+1\b', s), 'refuse modifying hardlinked file: '+path)
            self.cmd(f'rm "{path}"', True)
        with tempfile.TemporaryDirectory(prefix='az01-write-', dir=self.path.parent) as tmp:
            src = Path(tmp)/'data'
            src.write_bytes(data)
            self.cmd(f'write "{src}" "{path}"', True)
        self.cmd(f'set_inode_field "{path}" mode 0{stat.S_IFREG | mode:o}', True)
        self.cmd(f'set_inode_field "{path}" uid 0', True)
        self.cmd(f'set_inode_field "{path}" gid 0', True)
        require(self.read(path) == data, 'write verification failed: '+path)

    def validate_link(self, path, target, overlay=None):
        """Resolve guest links component by component, without following host links."""
        writable(path)
        overlay = dict(overlay or {})
        overlay[path] = target
        parents = {'/': None}
        resolved = []
        pending = target.split('/') if isinstance(target, str) else []
        if isinstance(target, str) and not target.startswith('/'):
            pending = list(PurePosixPath(path).parts[1:-1]) + pending
        hops = 0
        while True:
            require(isinstance(target, str) and target and
                    not any(c in target for c in '\\\"\n\r\x00') and
                    all(ord(c) >= 32 for c in target), 'unsafe symlink target')
            if target.startswith('/'):
                resolved = []
            while pending:
                name = pending.pop(0)
                if name in ('', '.'):
                    continue
                if name == '..':
                    require(resolved, 'symlink escapes guest root: '+path)
                    resolved.pop()
                    continue
                current = '/'+'/'.join([*resolved, name])
                writable(current)
                parent = '/'+'/'.join(resolved)
                if parents[parent] is None:
                    parents[parent] = self.entries(parent)
                meta = parents[parent].get(name)
                if current in overlay:
                    link = overlay[current]
                else:
                    link = None
                    if meta and stat.S_ISLNK(meta[1]):
                        info = self.cmd(f'stat "{current}"')
                        fast = re.search(r'^Fast link dest: "(.*)"$', info, re.M)
                        if fast:
                            link = fast[1]
                        else:
                            try:
                                link = self.read(current).decode('utf-8')
                            except UnicodeDecodeError as exc:
                                raise SafetyError('invalid guest symlink encoding') from exc
                if link is not None:
                    hops += 1
                    require(hops <= 40, 'symlink loop or excessive chain: '+path)
                    target = link
                    pending = link.split('/') + pending
                    break
                parents[current] = None if meta and stat.S_ISDIR(meta[1]) else {}
                resolved.append(name)
            else:
                return '/'+'/'.join(resolved)

    def link(self, path, target, overlay=None):
        self.validate_link(path, target, overlay)
        self.ensure_parents(path)
        parent, name = str(PurePosixPath(path).parent), PurePosixPath(path).name
        existing = self.entries(parent).get(name)
        if existing:
            require(not stat.S_ISDIR(existing[1]), 'refuse replacing directory: '+path)
            self.cmd(f'rm "{path}"', True)
        self.cmd(f'symlink "{path}" "{target}"', True)


MIGRATION_SOURCE = Path(__file__).resolve().parents[2] / 'rootfs-overlay/usr/libexec/enginex-migration'
LEGACY_SHELL = MIGRATION_SOURCE.read_text()
MIGRATE = LEGACY_SHELL + '\nmigrate_data\n'



PREPARE = b'''#!/bin/sh
set -eu
umask 077
# Internal storage can be full. One free-space reading decides: below the floor (the UI packs 18 MiB and the
# suite 25 MiB that a first start after an update unpacks, the 11 MiB of QML byte-code Engine builds again, 16 MiB
# that ext4 keeps for itself, the rest in KiB), what our own programs make again by themselves goes first, oldest
# first, until the floor is met.
# Never touched: the DJ's music, Engine's library and artwork, settings, sign-ins, SSH keys, the HFS+ library
# generations and their upper directories, staged libraries of other players, Mods and their data.
floor=${ENGINEX_DATA_FLOOR_KIB:-@FLOOR@}
free_kib() { set -- $(stat -f -c '%f %S' /data 2>/dev/null); [ $# = 2 ] && echo $(($1 * ($2 / 1024))); }
room() { kib=$(free_kib) || return 0; [ "$kib" -ge "$floor" ]; }
# Only what is ours is removed, and only when nothing else hangs on it: a name with no character outside the alphabet our own
# names have (mountinfo writes the others as escapes), not a link, no mount point on it or below it (rm -rf would empty a
# mounted file system before it failed). One mount table is read for all of them, only on this path. A removal that fails
# leaves the file and the step goes on.
mounted() { printf '%s\\n' "$mounts" | awk -v p="$1" '$0 == p || index($0, p "/") == 1 { f = 1 } END { exit !f }'; }
reap() { # <tree|file>: the paths on stdin, oldest first, each removed while the floor is out of reach
    while IFS= read -r path; do
        room && return 0
        case $path in *[!A-Za-z0-9._/-]*) continue ;; esac
        [ ! -L "$path" ] || continue
        ! mounted "$path" || continue
        if [ "$1" = file ]; then [ ! -f "$path" ] || rm -f -- "$path" || :; else rm -rf -- "$path" || :; fi
    done
    return 0
}
make_room() {
    e=/data/enginex
    # No mount table, no removal: a mounted file system must never be emptied.
    mounts=$(awk '{ print $5 }' "${ENGINEX_MOUNTINFO:-/proc/self/mountinfo}" 2>/dev/null) || :
    [ -n "$mounts" ] || return 0
    # 1. leftovers of interrupted runs
    ls -dtr $e/.prepare.* $e/ui/.install.* $e/bin/enginex-suite.*.tmp $e/Stream/.part-* $e/Stream/.deemix-*.part \
        $e/shadow-v3/*/.fetch-* 2>/dev/null | reap tree
    # 2. the private QML byte-code cache (Qt compiles it again)
    echo $e/ui/qml-cache | reap tree
    # 3. start-up reports beyond the newest three, never the one the marker names
    room || {
        latest=$(cat $e/ui/boot-report-latest 2>/dev/null || :)
        ls -tr $e/logs 2>/dev/null | grep -E '^EngineX-boot-report-[0-9]{8}T[0-9]{6}[.][0-9]{9}Z(-[1-9][0-9]?)?[.]txt$' |
            awk '{ a[NR] = $0 } END { for (i = 1; i <= NR - 3; i++) print a[i] }' |
            while IFS= read -r n; do [ "$n" = "$latest" ] || echo "$e/logs/$n"; done | reap file
    }
    # 4. generated export files the published export no longer names (stream-sync writes them again). Only when that export is the
    # whole file the bridge wrote and still names some: the marker it writes right after holds the file's size and mtime
    # (a truncated, replaced or foreign file does not match it), and a name found proves the paths can be read. Else every one stays.
    room || {
        p=$e/prolink-export/PIONEER
        stamp=$(cat $p/rekordbox/.enginex-generated 2>/dev/null || :)
        ns=${stamp#*:}
        named=
        [ -n "$stamp" ] && [ "${stamp%%:*}:${ns%?????????}" = "$(stat -c '%s:%Y' $p/rekordbox/export.pdb 2>/dev/null)" ] &&
            named=$(grep -ao '/PIONEER/USBANLZ/P[0-9]*/ANLZ0000[.]DAT' $p/rekordbox/export.pdb | sed 's|^/PIONEER/USBANLZ/||; s|/.*||' || :)
        [ -z "$named" ] || ls -tr $p/USBANLZ 2>/dev/null | grep -E '^P[0-9]+$' |
            while IFS= read -r n; do case " $(echo $named) " in *" $n "*) ;; *) echo "$p/USBANLZ/$n" ;; esac; done | reap tree
    }
    # 5. the stream download cache: the names, the order and the regular files only that Trim in deemixclient uses
    room || ls -tr $e/Stream 2>/dev/null | grep -E '^((netease-|soundcloud-|beatport-)?[0-9]+[.](flac|mp3|mp4)|spotify-[A-Za-z0-9]+[.](ogg|flac|mp3|mp4)|applemusic-(i[.])?[A-Za-z0-9]+[.]flac|nas-[0-9a-f]{64}[.][^/]*|subsonic-[A-Za-z0-9_-]*[.][^/]*)$' |
        while IFS= read -r n; do echo "$e/Stream/$n"; done | reap file
}
low=
room || { make_room; room || low=${kib:-0}; }
@MIGRATE@
for path in /data/enginex /data/enginex/authorized_keys /data/enginex/ssh_host_ed25519_key /data/enginex/ssh_host_ed25519_key.pub; do
    [ ! -L "$path" ] || { echo "Refusing persistent SSH symlink: $path" >&2; exit 1; }
done
mkdir -p /data/enginex
chmod 700 /data/enginex
# A write that cannot be finished for want of room keeps the file it would have replaced: the step goes on and says
# so once at the end. A failure with room left is not ours to swallow: it stays fatal, as before.
# On a full ext4 the status of a write cannot be trusted (BusyBox awk says 0 when its output was cut, and ext4 then renames
# the empty copy over the original), so with the floor out of reach nothing is replaced at all: `hold` says so up front.
unwritten=
unwritten_add() { case ", $unwritten, " in *", $1, "*) ;; *) unwritten="${unwritten:+$unwritten, }$1" ;; esac; }
hold() { # <what>: the floor could not be met, so this write is not tried
    [ -n "$low" ] || return 1
    unwritten_add "$1"
}
settle() { # <what> <command...>
    what=$1; shift
    "$@" && return 0
    room && return 1
    unwritten_add "$what"
}
# put <file> <text>: through a temporary file of its own, so a full disk never leaves half a file in the old one's place.
put() { printf '%s\n' "$2" > "$1.new" && mv -f "$1.new" "$1" || { rm -f "$1.new"; return 1; }; }
work=
ensure_work() { [ -n "$work" ] || work=$(mktemp -d /data/enginex/.prepare.XXXXXX 2>/dev/null) || work=; [ -n "$work" ]; }
trap '[ -z "$work" ] || rm -rf "$work"' 0
# Public images seed no key: SSH stays off until the owner adds one (#46).
seed_keys() {
    [ ! -e /data/enginex/authorized_keys ] && [ -s /usr/share/enginex/authorized_keys ] || return 0
    ! hold 'SSH keys' || return 0
    ensure_work && cp /usr/share/enginex/authorized_keys "$work/authorized_keys" &&
        chmod 600 "$work/authorized_keys" && mv "$work/authorized_keys" /data/enginex/authorized_keys
}
# Public images up to 5.0.4.1 seeded every deck with the maintainer's key.
retired=@RETIRED@
retire_key() {
    [ -f /data/enginex/authorized_keys ] && [ ! -e /data/enginex/keep-release-key ] &&
        grep -qF "$retired" /data/enginex/authorized_keys &&
        ! grep -qsF "$retired" /usr/share/enginex/authorized_keys || return 0
    ! hold 'SSH keys' || return 0
    ensure_work || return 1
    grep -vF "$retired" /data/enginex/authorized_keys > "$work/authorized_keys"
    # grep says 1 when nothing is left to write, 2 when it could not read or write
    [ $? -le 1 ] && chmod 600 "$work/authorized_keys" && mv "$work/authorized_keys" /data/enginex/authorized_keys
}
host_key() {
    [ ! -e /data/enginex/ssh_host_ed25519_key ] || return 0
    ! hold 'SSH host key' || return 0
    ensure_work && /usr/bin/ssh-keygen -q -t ed25519 -N '' -f "$work/ssh_host_ed25519_key" &&
        mv "$work/ssh_host_ed25519_key" /data/enginex/ssh_host_ed25519_key &&
        mv "$work/ssh_host_ed25519_key.pub" /data/enginex/ssh_host_ed25519_key.pub
}
settle 'SSH keys' seed_keys
settle 'SSH keys' retire_key
[ ! -f /data/enginex/authorized_keys ] || chmod 600 /data/enginex/authorized_keys
settle 'SSH host key' host_key
host_key_ok() { [ -f /data/enginex/ssh_host_ed25519_key ] && /usr/bin/ssh-keygen -y -P '' -f /data/enginex/ssh_host_ed25519_key >/dev/null; }
settle 'SSH host key' host_key_ok

# A firmware update rewrites / but never /data: install the image's UI packs
# once per release, before Engine starts (engine.service orders after this unit).
install_ui() {
    archive=${ENGINEX_UI_ARCHIVE:-/usr/share/enginex/ui-packs.tar.xz}
    ui=${ENGINEX_UI_DIR:-/data/enginex/ui}
    [ -f "$archive" ] || return 0
    version=
    [ ! -f /etc/enginex/version.txt ] || { IFS= read -r version < /etc/enginex/version.txt || [ -n "$version" ]; } 2>/dev/null || version=
    [ -n "$version" ] || version=unknown
    # Releases keep their version (5.0.4.1) across rebuilds: commit to the full archive digest.
    id=$(sha256sum < "$archive" | cut -d' ' -f1)
    pack_ver= pack_id=
    [ ! -f "$ui/.pack-version" ] || { IFS= read -r pack_ver < "$ui/.pack-version" || [ -n "$pack_ver" ]; } 2>/dev/null || pack_ver=
    [ ! -f "$ui/.pack-id" ] || { IFS= read -r pack_id < "$ui/.pack-id" || [ -n "$pack_id" ]; } 2>/dev/null || pack_id=
    if [ -d "$ui/packs" ] && [ "$pack_ver" = "$version" ] && [ "$pack_id" = "$id" ]; then
        # Same release: engine-ui-guard owns the crash state (#140). Clearing boot-token
        # here hid every hang from it, so a stuck deck never reached safe-mode.
        return 0
    fi
    for path in "$ui" "$ui/packs" "$ui/icons"; do
        [ ! -L "$path" ] || { echo "Refusing UI symlink: $path" >&2; return 1; }
    done
    ! hold 'UI packs' || return 0
    umask 022
    mkdir -p "$ui"
    stage=$(mktemp -d "$ui/.install.XXXXXX") || return 1
    if ! xzcat "$archive" | tar -C "$stage" -xf - || [ ! -d "$stage/packs" ]; then
        rm -rf "$stage"
        return 1
    fi
    for name in packs icons; do
        [ -d "$stage/$name" ] || continue
        rm -rf "$ui/$name.replaced"
        [ ! -e "$ui/$name" ] || mv "$ui/$name" "$ui/$name.replaced" || { rm -rf "$stage"; return 1; }
        mv "$stage/$name" "$ui/$name" || {
            [ ! -e "$ui/$name.replaced" ] || mv "$ui/$name.replaced" "$ui/$name"
            rm -rf "$stage"
            return 1
        }
        rm -rf "$ui/$name.replaced"
    done
    rm -rf "$stage"
    # Only a new version or an explicit console reset leaves stock fallback.
    # Repacking the same release must not silently re-enable a broken hook.
    if [ "$(cat "$ui/.pack-version" 2>/dev/null)" != "$version" ]; then
        rm -f "$ui/safe-mode" "$ui/mods-quarantined" "$ui/boot-count" "$ui/boot-token" "$ui/boot-ready" \
            "$ui/last-crash" "$ui/boot-failures" "$ui/boot-window" "$ui/boot-progress" "$ui/boot-stage" "$ui/boot-report-latest"
    fi
    # A .qmlc cached from the old packs must not be read against the new ones.
    rm -rf "${ENGINEX_ENGINE_DATA_DIR:-/data/AppDataUser/AIR Music Technology/Engine}/.cache/qml"
    put "$ui/.pack-version" "$version" && put "$ui/.pack-id" "$id" &&
        put "${ENGINEX_VERSION_FILE:-/data/enginex/version.txt}" "$version"
}

# Restore the last saved time zone into Engine.conf before Engine starts, without
# overwriting a newer non-UTC TZEnvVar that Engine flushed on a clean shutdown.
valid_tz() {
    zdir=${ENGINEX_ZONEINFO_DIR:-/usr/share/zoneinfo}
    if [ "$1" = UTC ]; then
        [ -f "$zdir/UTC" ]
        return $?
    fi
    case $1 in
        ''|/*|*/|*//*|*..*|*[![:alnum:]_+/-]*) return 1 ;;
        */*) ;;
        *) return 1 ;;
    esac
    [ "${#1}" -le 63 ] || return 1
    old_ifs=$IFS; IFS=/
    for seg in $1; do
        IFS=$old_ifs
        [ -n "$seg" ] && [ "$seg" != "." ] && [ "${#seg}" -le 32 ] || return 1
    done
    IFS=$old_ifs
    [ -f "$zdir/$1" ]
}

read_engine_tz() {
    [ -f "$1" ] || return 0
    awk '
        /^\\[TimeDateSettings\\][[:space:]]*$/ { in_sec = 1; next }
        /^\\[.*\\]/ { in_sec = 0; next }
        in_sec && /^TZEnvVar[[:space:]]*=/ {
            sub(/^TZEnvVar[[:space:]]*=[[:space:]]*/, "")
            sub(/[[:space:]]*$/, "")
            print
            exit
        }
    ' "$1"
}

should_restore_tz() {
    conf=$1
    tz_file=$2
    [ -f "$conf" ] || return 0
    cur=$(read_engine_tz "$conf")
    case $cur in
        ''|Universal) return 0 ;;
        UTC|Etc/UTC) [ ! "$conf" -nt "$tz_file" ] && return 0 ;;
    esac
    [ "$tz_file" -nt "$conf" ]
}

write_engine_tz() {
    conf_dir=$1
    tz=$2
    tz_file=$3
    air_dir="$conf_dir/AIR Music Technology"
    conf="$air_dir/Engine.conf"
    for chk in "$conf_dir" "$air_dir" "$conf"; do
        [ ! -L "$chk" ] || { echo "Refusing Engine.conf symlink: $chk" >&2; return 1; }
    done
    should_restore_tz "$conf" "$tz_file" || return 0
    ! hold 'time zone' || return 0
    (
        umask 022
        mkdir -p "$air_dir"
        tmp="$conf.tmp.$$"
        if [ -f "$conf" ]; then
            awk -v tz="$tz" '
                BEGIN { in_sec = 0; seen_sec = 0; wrote = 0 }
                /^\\[TimeDateSettings\\][[:space:]]*$/ { in_sec = 1; seen_sec = 1; print; next }
                /^\\[.*\\]/ {
                    if (in_sec && !wrote) { print "TZEnvVar=" tz; wrote = 1 }
                    in_sec = 0; print; next
                }
                in_sec && /^TZEnvVar[[:space:]]*=/ {
                    if (!wrote) { print "TZEnvVar=" tz; wrote = 1 }
                    next
                }
                { print }
                END {
                    if (!seen_sec) {
                        if (NR > 0) print ""
                        print "[TimeDateSettings]"
                        print "TZEnvVar=" tz
                    } else if (!wrote) {
                        print "TZEnvVar=" tz
                    }
                }
            ' "$conf" > "$tmp" || { rm -f "$tmp"; exit 1; }
            # awk says 0 for output it could not write: the copy keeps every line of the original or it is not used
            [ "$(wc -l < "$tmp")" -ge "$(wc -l < "$conf")" ] || { rm -f "$tmp"; exit 1; }
        else
            printf '[TimeDateSettings]\\nTZEnvVar=%s\\n' "$tz" > "$tmp" || { rm -f "$tmp"; exit 1; }
        fi
        if cmp -s "$tmp" "$conf" 2>/dev/null; then
            rm -f "$tmp"
        else
            chmod 644 "$tmp"
            mv "$tmp" "$conf"
        fi
    )
}

restore_timezone() {
    tz_failed=
    tz_file=${ENGINEX_TZ_STATE_FILE:-/data/enginex/state/timezone}
    [ ! -L /data/enginex/state ] && [ ! -L "$tz_file" ] || { echo "Refusing timezone symlink: $tz_file" >&2; return 1; }
    [ -f "$tz_file" ] || return 0
    tz=$(awk '{gsub(/\\r/, ""); gsub(/^[[:space:]]+|[[:space:]]+$/, ""); gsub(/ /, "_"); print; exit}' "$tz_file")
    valid_tz "$tz" || return 0
    cfg_root=${ENGINEX_CONFIG_DIR:-/data/.config}
    [ ! -L "$cfg_root" ] || { echo "Refusing .config symlink: $cfg_root" >&2; return 1; }
    found=0
    for d in "$cfg_root"/*.user.settings; do
        [ -d "$d" ] || continue
        found=1
        write_engine_tz "$d" "$tz" "$tz_file" || tz_failed=1
    done
    if [ "$found" = 0 ]; then
        pfile=${ENGINEX_PRODUCT_CODE_FILE:-/sys/firmware/devicetree/base/inmusic,product-code}
        if [ -f "$pfile" ]; then
            prod=$(tr -d '\\000\\r\\n ' < "$pfile" | tr '[:upper:]' '[:lower:]')
            case $prod in
                ''|*[!a-z0-9_-]*) ;;
                *) write_engine_tz "$cfg_root/$prod.user.settings" "$tz" "$tz_file" || tz_failed=1 ;;
            esac
        fi
    fi
    [ -z "$tz_failed" ]
}
install_ui || { echo "enginex-prepare: UI packs not installed" >&2; room || unwritten_add 'UI packs'; }
restore_timezone || { echo "enginex-prepare: timezone not restored" >&2; room || unwritten_add 'time zone'; }
# The one line for the journal and the start-up report (its journal section carries this unit's lines).
[ -z "$low" ] || echo "enginex-prepare: internal storage is full ($low KiB free); not written: ${unwritten:-nothing}" >&2
'''
# Public half of the key public images up to 5.0.4.1 shipped (#46). Not a secret.
RETIRED_RELEASE_KEY = b'AAAAC3NzaC1lZDI1NTE5AAAAIC6p0NjBPb0vPCGB3XloshlMtXoYgVc6ig+JQAYnVUSz'
# What a first start after an update needs on /data, in KiB: the UI packs 18,016 KiB and the suite 24,972 KiB it
# unpacks, the 10,816 KiB of QML byte-code Engine builds again (all measured in the sandbox on the SC5000 image), about
# 1 MiB of reports and state, and the 16 MiB ext4 keeps for itself that statfs still counts as free: 70 MiB, taken as 72.
DATA_FLOOR_KIB = 72 * 1024
PREPARE = (PREPARE.replace(b'@RETIRED@', RETIRED_RELEASE_KEY).replace(b'@MIGRATE@', MIGRATE.encode())
           .replace(b'@FLOOR@', str(DATA_FLOOR_KIB).encode()))

# Engine 4.3.4 left copies of these in the /etc overlay upper layer; they
# shadow the 5.0.4 lower /etc (telemetry hosts blocking connman's online check,
# stale connman/edisksd settings). Removing upper entries while /etc is mounted
# is not seen until reboot, so this runs once per epoch before etc.mount.
ETC_RESET_TEMPLATE = '''#!/bin/sh
set -eu
@MIGRATE@
epoch=@EPOCH@
upper=/data/system/etc/overlay
marker=/data/enginex/etc-overlay-epoch
for path in /data/system /data/system/etc "$upper" /data/enginex "$marker"; do
    [ ! -L "$path" ] || { echo "Refusing /etc overlay symlink: $path" >&2; exit 1; }
done
if [ -f "$marker" ] && [ "$(cat "$marker")" = "$epoch" ]; then
    exit 0
fi
if [ -d "$upper" ]; then
    for name in hosts resolv.conf connman dnsmasq.d edisksd systemd/timesyncd.conf systemd/timesyncd.conf.d@MANAGED@; do
        rm -rf -- "$upper/$name"
    done
fi
mkdir -p /data/enginex
chmod 700 /data/enginex
# No room for the marker: the removals above are made again, harmlessly, at the next boot.
{ printf '%s\n' "$epoch" > "$marker.tmp" && mv "$marker.tmp" "$marker"; } ||
    { rm -f "$marker.tmp"; echo "enginex-etc-reset: epoch marker not written; internal storage may be full" >&2; }
'''


def etc_reset(epoch='engine-5.0.4', managed=()):
    """The reset script for one build. A new epoch (version + /etc content of the
    overlay) also drops upper-layer copies of every /etc file the image ships, so
    a live-deployed guard, hook or drop-in cannot shadow the new image (#33)."""
    require(re.fullmatch(r'[A-Za-z0-9._-]{1,64}', epoch), 'invalid epoch')
    for name in managed:
        require(re.fullmatch(r'[A-Za-z0-9._@+-]+(/[A-Za-z0-9._@+-]+)*', name) and '..' not in name.split('/'),
                'unsafe /etc path for reset: ' + name)
    return (ETC_RESET_TEMPLATE.replace('@MIGRATE@', MIGRATE).replace('@EPOCH@', epoch)
            .replace('@MANAGED@', ''.join(' ' + n for n in sorted(managed))).encode())


ETC_RESET = etc_reset()

SSHD_CONFIG = b'''Port 22
HostKey /data/enginex/ssh_host_ed25519_key
AuthorizedKeysFile /data/enginex/authorized_keys
PermitRootLogin prohibit-password
PasswordAuthentication no
PermitEmptyPasswords no
KbdInteractiveAuthentication no
AuthenticationMethods publickey
PubkeyAuthentication yes
UsePAM no
AllowUsers root
PidFile /run/enginex-sshd.pid
Subsystem sftp /usr/libexec/sftp-server
'''

UNITS = {
    'enginex.target': '''[Unit]
Description=EngineX OS services
Requires=enginex-prepare.service
Wants=enginex-sshd.service
After=etc.mount var.mount var-lib.mount data.mount enginex-prepare.service
''',
    'enginex-prepare.service': '''[Unit]
Description=Prepare persistent EngineX OS access
# Only mounts the rootfs defines: 5.0.4 has etc.mount and var.mount, 5.3.0 has
# neither, and Requires= on a missing unit failed this unit and SSH with it.
RequiresMountsFor=/data /etc /var
Before=enginex-sshd.service engine.service stream-sync.service
[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/libexec/enginex-prepare
''',
    'enginex-etc-reset.service': '''[Unit]
Description=Drop stale Engine 4.3.4 /etc overlay entries
DefaultDependencies=no
RequiresMountsFor=/data
Before=etc.mount
[Service]
Type=oneshot
ExecStart=/usr/libexec/enginex-etc-reset
''',
    'enginex-sshd.service': '''[Unit]
Description=EngineX OS public key SSH
Requires=enginex-prepare.service
After=enginex-prepare.service network.target
Conflicts=sshd.service sshd.socket
# No key, no SSH: public images ship none (#46).
ConditionFileNotEmpty=/data/enginex/authorized_keys
[Service]
Type=simple
ExecStartPre=/usr/bin/mkdir -p /run/sshd
ExecStart=/usr/sbin/sshd -D -e -f /usr/share/enginex/sshd_config
Restart=on-failure
''',
}


def public_key(data):
    require(len(data) < 16384 and '\x00' not in data, 'invalid public key size')
    lines = data.strip().splitlines()
    require(len(lines) == 1, 'provide exactly one public key (no options)')
    fields = lines[0].split()
    require(len(fields) >= 2 and fields[0] in ('ssh-ed25519', 'ssh-rsa',
            'ecdsa-sha2-nistp256', 'ecdsa-sha2-nistp384', 'ecdsa-sha2-nistp521'),
            'unsupported key type or authorized_keys options')
    try:
        raw = base64.b64decode(fields[1], validate=True)
        n = struct.unpack('>I', raw[:4])[0]
        require(raw[4:4+n].decode('ascii') == fields[0], 'public key algorithm mismatch')
        # Validate the complete SSH key with OpenSSH, including truncated payloads.
        p = subprocess.run(['ssh-keygen', '-l', '-f', '-'], input=lines[0]+'\n',
                           capture_output=True, text=True)
        require(p.returncode == 0, 'invalid SSH public key')
    except (ValueError, struct.error, UnicodeError) as exc:
        raise SafetyError('malformed SSH key') from exc
    return (lines[0]+'\n').encode()


# Files enginex-debloat --root rewrites in a staged root (#33). Copied out of the
# image, patched by the overlay's own script and written back, so the offline
# image and the runtime script share one definition.
DEBLOAT_INPUTS = ('/usr/Engine/Scripts/engine', '/usr/Engine/Scripts/setup-prerequisites.sh',
                  '/usr/Engine/Scripts/setup-usb-gadget.sh', '/usr/Engine/Scripts/encrypt-fs.sh',
                  '/etc/hosts')


def offline_debloat(fs, script):
    with tempfile.TemporaryDirectory(prefix='az01-debloat-', dir=fs.path.parent) as tmp:
        root = Path(tmp) / 'root'
        (root/'usr/Engine/Scripts').mkdir(parents=True)
        (root/'etc').mkdir()
        before = {}
        for path in DEBLOAT_INPUTS:
            try:
                data = fs.read(path)
            except SafetyError:
                continue
            (root/path[1:]).write_bytes(data)
            before[path] = data
        script_path = Path(tmp) / 'enginex-debloat'
        script_path.write_bytes(script)
        (Path(tmp) / 'enginex-migration').write_text(LEGACY_SHELL)
        p = subprocess.run(['sh', str(script_path), '--root', str(root)], capture_output=True, text=True)
        require(p.returncode == 0, 'enginex-debloat --root failed: ' + (p.stdout + p.stderr)[-800:])
        for source in sorted(root.rglob('*')):
            dest = '/' + source.relative_to(root).as_posix()
            if source.is_symlink():
                fs.link(dest, os.readlink(source))
            elif source.is_file():
                data = source.read_bytes()
                if before.get(dest) != data:
                    mode = 0o755 if dest.startswith('/usr/Engine/Scripts/') else 0o644
                    fs.write(dest, data, mode)


# A hotfix of a release adds a fifth number: 5.3.0.1.1 follows 5.3.0.1.
VERSION_RE = re.compile(r'\d+(\.\d+){1,4}')


def inject(fs, key=None, services=(), overlay=None, version=None):
    additions, links, planned = {}, {}, {}
    if overlay:
        root = Path(overlay)
        require(root.is_dir() and not root.is_symlink(), 'overlay must be a real directory')
        for source in sorted(root.rglob('*')):
            s = source.lstat()
            dest = '/'+source.relative_to(root).as_posix()
            writable(dest)
            require(stat.S_ISDIR(s.st_mode) or stat.S_ISLNK(s.st_mode) or
                    (stat.S_ISREG(s.st_mode) and s.st_nlink == 1),
                    'overlay hardlinks and special files forbidden: '+dest)
            planned[dest] = None
            if stat.S_ISLNK(s.st_mode):
                links[dest] = planned[dest] = os.readlink(source)
            elif stat.S_ISREG(s.st_mode):
                additions[dest] = (source.read_bytes(), stat.S_IMODE(s.st_mode) & 0o755)
        for path, target in links.items():
            fs.validate_link(path, target, planned)
    service_data = {}
    for source in services:
        source = Path(source)
        require((re.fullmatch(r'enginex-[a-z0-9-]+@?\.service', source.name) or
                 source.name == 'engine-guardian.service') and
                source.name not in UNITS and source.name not in service_data,
                'custom service must have a unique supported service name')
        data = source.read_bytes()
        require(b'[Service]' in data and b'ExecStart=' in data and b'\x00' not in data,
                'invalid custom service')
        service_data[source.name] = data
    if version is not None:
        require(VERSION_RE.fullmatch(version), 'invalid --set-version (e.g. 5.0.4.1)')
        # The deck's update check reads it; the release tag compares against it.
        additions['/etc/enginex/version.txt'] = ((version + '\n').encode(), 0o644)
    etc = sorted(p for p in additions if p.startswith('/etc/'))
    digest = hashlib.sha256()
    for path in etc:
        digest.update(path.encode() + b'\0' + additions[path][0] + b'\0')
    epoch = '%s-%s' % (version or 'engine-5.0.4', digest.hexdigest()[:12]) if etc else 'engine-5.0.4'
    for path, (data, mode) in additions.items():
        fs.write(path, data, mode)
    for path, target in links.items():
        fs.link(path, target, planned)
    if '/usr/local/bin/enginex-debloat' in additions:
        offline_debloat(fs, additions['/usr/local/bin/enginex-debloat'][0])
    if key:  # private builds only; public releases ship no key (#46)
        fs.write('/usr/share/enginex/authorized_keys', key, 0o600)
    fs.write('/usr/share/enginex/sshd_config', SSHD_CONFIG)
    fs.write('/usr/libexec/enginex-prepare', PREPARE, 0o755)
    # legacy/stems-runtime-prepare: the live Stems deployment of 2026-11-03 put it
    # in the /etc upper layer; its /usr/local/bin overlay would shadow the image's
    # stems-processor wrapper.
    managed = [p[len('/etc/'):] for p in etc]
    if etc:
        managed += sorted(p[len('/etc/'):] for p in links if p.startswith('/etc/'))
        # Up to 5.3.0.4 the same files had legacy names (#234), and an image of that time could
        # leave copies and an old image-config link in the upper layer: whole old and new
        # directories go, since the image ships the canonical /etc/enginex directory.
        managed = legacy.managed_paths(managed)
    fs.write('/usr/libexec/enginex-etc-reset', etc_reset(epoch, managed), 0o755)
    # A locked root account is rejected even for public-key auth with UsePAM=no.
    # A fresh random unreachable password hash unlocks the account; SSH password
    # and interactive authentication remain explicitly disabled.
    shadow = fs.read('/etc/shadow').decode().splitlines()
    require(sum(line.startswith('root:') for line in shadow) == 1, 'ambiguous root account')
    p = subprocess.run(['openssl', 'passwd', '-6', '-stdin'], input=secrets.token_hex(64),
                       capture_output=True, text=True)
    require(p.returncode == 0 and p.stdout.startswith('$6$'), 'cannot generate root password hash')
    for i, line in enumerate(shadow):
        if line.startswith('root:'):
            fields = line.split(':')
            fields[1] = p.stdout.strip()
            shadow[i] = ':'.join(fields)
    fs.write('/etc/shadow', ('\n'.join(shadow)+'\n').encode(), 0o400)
    for name, content in UNITS.items():
        fs.write('/usr/lib/systemd/system/'+name, content.encode())
    fs.link('/usr/lib/systemd/system/multi-user.target.wants/enginex.target',
            '/usr/lib/systemd/system/enginex.target')
    fs.link('/usr/lib/systemd/system/etc.mount.wants/enginex-etc-reset.service',
            '/usr/lib/systemd/system/enginex-etc-reset.service')
    for name, data in service_data.items():
        fs.write('/usr/lib/systemd/system/'+name, data)
        fs.write('/usr/lib/systemd/system/'+name+'.d/enginex-ordering.conf',
                 b'[Unit]\nRequires=enginex-prepare.service\n'
                 b'After=enginex-prepare.service etc.mount var.mount\n')
        if not name.endswith('@.service'):
            fs.link('/usr/lib/systemd/system/enginex.target.wants/'+name,
                    '/usr/lib/systemd/system/'+name)


def new_output(path):
    p = Path(path).absolute()
    require(not p.exists() and not p.is_symlink(), 'output exists; refusing overwrite: '+str(p))
    require(p.parent.is_dir(), 'output parent does not exist')
    # Resolve parent aliases before checking worktree ancestry. A lab symlink
    # pointing into a worktree subdirectory must not bypass the binary rule.
    p = p.parent.resolve(strict=True)/p.name
    require(not p.exists() and not p.is_symlink(), 'output exists: '+str(p))
    require(safe_host_path(p), 'unsafe host output path')
    # Never write firmware into this or any other git worktree.
    require(not any((a/'.git').exists() for a in [p.parent, *p.parent.parents]),
            'binary output must be outside every git worktree')
    return p


def check_fs(path):
    p = subprocess.run(['e2fsck', '-fn', str(path)], capture_output=True, text=True)
    require(p.returncode == 0, 'filesystem check failed: '+(p.stdout+p.stderr)[-1500:])


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest='command', required=True)
    for name in ('info', 'unpack', 'patch-rootfs', 'repack'):
        s = sub.add_parser(name)
        s.add_argument('original', type=Path, help='pristine official AZ01 image')
        if name == 'unpack':
            s.add_argument('--output', required=True, help='new external directory')
        elif name == 'patch-rootfs':
            s.add_argument('--output', required=True, help='new external ext2 image')
            s.add_argument('--ssh-public-key', type=Path, help='seed key for a private build; public releases omit it')
            s.add_argument('--overlay', type=Path)
            s.add_argument('--service', action='append', default=[], type=Path)
            s.add_argument('--set-version', help='EngineX release written to /etc/enginex/version.txt, e.g. 5.0.4.1')
            s.add_argument('--splash', type=Path, help='custom 4,096,000-byte splash payload')
            s.add_argument('--recoverysplash', type=Path, help='custom 4,096,000-byte recoverysplash payload')
            s.add_argument('--grow', action='store_true',
                           help=f'grow the file system to {GEN1_ROOTFS_KIB} KiB and refuse a result with less than '
                                f'{GEN1_MIN_FREE_KIB} KiB / {GEN1_MIN_FREE_INODES} inodes usable (release builds)')
        elif name == 'repack':
            s.add_argument('--rootfs', required=True, type=Path)
            s.add_argument('--grow', action='store_true',
                           help=f'the rootfs was grown by patch-rootfs --grow: accept exactly {GEN1_ROOTFS_KIB} KiB')
            s.add_argument('--splash', type=Path, help='custom 4,096,000-byte splash payload')
            s.add_argument('--recoverysplash', type=Path, help='custom 4,096,000-byte recoverysplash payload')
            s.add_argument('--output', required=True, help='new external AZ01 image')
    args = parser.parse_args(argv)
    try:
        image = Image(args.original.read_bytes())
        if args.command == 'info':
            print(json.dumps(image.info(), indent=2))
            return 0
        output = new_output(args.output)
        if args.command == 'unpack':
            # Build privately, publish only after every check succeeds.
            with tempfile.TemporaryDirectory(prefix='az01-unpack-', dir=output.parent) as temp:
                work = Path(temp)
                for part in image.parts:
                    (work/(part['name']+'.payload')).write_bytes(image.payload(part['name']))
                with (work/'rootfs.ext2').open('wb') as f:
                    inflate(image.payload(), f)
                ExtFS(work/'rootfs.ext2')
                (work/'manifest.json').write_text(json.dumps(image.info(), indent=2)+'\n')
                os.rename(work, output)
        else:
            with tempfile.TemporaryDirectory(prefix='az01-work-', dir=output.parent) as temp:
                stock = Path(temp)/'stock.ext2'
                with stock.open('wb') as f:
                    inflate(image.payload(), f)
                original_fs = ExtFS(stock)
                before = original_fs.snapshot()
                if args.command == 'patch-rootfs':
                    if getattr(args, 'splash', None):
                        require(args.splash.is_file(), 'splash must be a regular file')
                        require(len(args.splash.read_bytes()) == 4096000, 'splash payload must be 4096000 bytes')
                    if getattr(args, 'recoverysplash', None):
                        require(args.recoverysplash.is_file(), 'recoverysplash must be a regular file')
                        require(len(args.recoverysplash.read_bytes()) == 4096000, 'recoverysplash payload must be 4096000 bytes')
                    key = public_key(args.ssh_public_key.read_text()) if args.ssh_public_key else None
                    candidate = Path(temp)/'patched.ext2'
                    shutil.copyfile(stock, candidate)
                    if args.grow:
                        check_fs(candidate)
                        ExtFS(candidate).grow(GEN1_ROOTFS_KIB)
                    inject(ExtFS(candidate), key, args.service, args.overlay, args.set_version)
                else:
                    require(args.rootfs.is_file() and not args.rootfs.is_symlink(),
                            'candidate must be a regular file')
                    candidate = Path(temp)/'candidate.ext2'
                    shutil.copyfile(args.rootfs, candidate)
                candidate_fs = ExtFS(candidate)
                expected, got = original_fs.geometry(), candidate_fs.geometry()
                if args.grow:  # only the size fields of a growth to GEN1_ROOTFS_KIB may differ
                    keep = lambda g: {k: v for k, v in g.items() if k not in GROWN_FIELDS}
                    # The file system itself, not only its file: a padded file or a shrunk file
                    # system in a file of the right length is no growth.
                    fs, stock_fs = candidate_fs.room(), original_fs.room()
                    require(got['image_size'] == GEN1_ROOTFS_KIB * 1024 and keep(got) == keep(expected) and
                            fs['blocks'] * fs['block_size'] == GEN1_ROOTFS_KIB * 1024 and
                            fs['blocks'] >= stock_fs['blocks'],
                            f'rootfs is not the stock one grown to {GEN1_ROOTFS_KIB} KiB')
                else:
                    require(got == expected, 'rootfs size/geometry/UUID/features changed; partition resize forbidden')
                require(candidate_fs.snapshot() == before,
                        'protected bootloader/MCU content, metadata or ancestor changed')
                check_fs(candidate)
                if args.command == 'patch-rootfs' and args.grow:
                    room = candidate_fs.room()
                    require(room['usable_kib'] >= GEN1_MIN_FREE_KIB and room['free_inodes'] >= GEN1_MIN_FREE_INODES,
                            f"rootfs keeps {room['usable_kib']} KiB and {room['free_inodes']} inodes usable, under the "
                            f"{GEN1_MIN_FREE_KIB} KiB / {GEN1_MIN_FREE_INODES} inodes margin (the ext4 driver holds "
                            f"back {room['reserve_blocks']} blocks): the image adds too much")
                if args.command == 'patch-rootfs':
                    os.link(candidate, output)
                else:
                    result = Path(temp)/'result.img'
                    current_img = image
                    if getattr(args, 'splash', None):
                        require(args.splash.is_file(), 'splash must be a regular file')
                        splash_bytes = args.splash.read_bytes()
                        current_img = Image(current_img.replace_partition('splash', splash_bytes))
                    if getattr(args, 'recoverysplash', None):
                        require(args.recoverysplash.is_file(), 'recoverysplash must be a regular file')
                        rec_bytes = args.recoverysplash.read_bytes()
                        current_img = Image(current_img.replace_partition('recoverysplash', rec_bytes))
                    if candidate.read_bytes() == stock.read_bytes():
                        result.write_bytes(current_img.data)
                    else:
                        compressed = compress_rootfs(candidate.read_bytes(), image.payload())
                        result.write_bytes(current_img.replace_partition('rootfs', compressed))
                    os.link(result, output)
        print(json.dumps(dict(output=str(output), verified=True)))
        return 0
    except (SafetyError, OSError, lzma.LZMAError, RecursionError) as exc:
        parser.exit(2, 'refused: '+str(exc)+'\n')


if __name__ == '__main__':
    raise SystemExit(main())
