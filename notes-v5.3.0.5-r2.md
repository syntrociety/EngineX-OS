## EngineX OS 5.3.0.5 r2 (`v5.3.0.5-r2`)

Unified rebuild from commit `0bf0e185` (`1,158` commits after `v5.3.0.5-r1` `147e37fb`, superseding the initial `v5.3.0.5-r2` build `c7331801`). Rebuilds all 16 firmware images, 8 Gen-2 data bundles, and 4 cross-platform `EngineX-Installer` archives, signed with Ed25519 against exact tag `v5.3.0.5-r2`. Rollback remains `v5.3.0.5-r1`.

基于提交 `0bf0e185` 的全平台统一重编版本（较 `v5.3.0.5-r1` `147e37fb` 推进 `1,158` 个提交，取代早期 `v5.3.0.5-r2` `c7331801` 构建）。包含全部 16 款机型固件镜像、8 个二代数据扩展包及 4 平台 `EngineX-Installer` 安装器，并已使用 Ed25519 密钥绑定精确标签 `v5.3.0.5-r2` 签名；回滚版本仍为 `v5.3.0.5-r1`。

---

### What's New in This Rebuild / 本次更新重点

#### Color FX, Pioneer Filter & Mixer FX Ergonomics / Color FX 隔离、Pioneer 风格滤波与 FX 交互
- **Color FX Button slot isolation (`color_fx_slot`, default `Echo` / `"Dub Echo"`)**: Enabling `Color FX Style` now replaces **only** the selected Sweep FX button (`Echo`, `Wash`, `Noise`, `Filter`, or `All`). Unselected buttons (`Filter`, `Wash`, `Noise`) and `None`/Bypass remain 100% stock Engine audio, with smooth ring-down when switching mid-tail. (`#363` Dub Echo & Space voicing + `armhf` `spare` passthrough included.)
  - **Color FX 按键槽位隔离（默认 `Echo` / `"Dub Echo"`）**：启用 `Color FX Style` 时，仅替换所选按键（可选 `Echo / Wash / Noise / Filter / All`），其余 Sweep FX 按键与关闭状态保持 100% 原厂声学处理，尾音期间切换按键可平滑衰减过渡（含 `#363` Dub Echo / Space 声学调校与 32 位 `armhf` `spare` 通道直通修复）。
- **Pioneer DJM-style Resonant `Filter` in `Color FX Style` (`Filter`)**: Adds a 24 dB/oct dual-stage cascaded TPT-SVF bipolar resonant Filter (CCW low-pass `18 kHz -> 45 Hz`, CW high-pass `30 Hz -> 9 kHz`, zero dry bleed, soft clipping, clickless bank initialization) alongside Space Echo, Tape Echo, Noise, Crush, Gate, and Sweep Delay.
  - **新增 Pioneer DJM 风格谐振 `Filter`**：在 `Color FX Style` 中新增 24 dB/oct 双级级联 TPT-SVF 双向谐振滤波器（左旋低通 `18 kHz -> 45 Hz`、右旋高通 `30 Hz -> 9 kHz`、零干声串音、软限幅与无爆音初始化）。
- **Logarithmic Audio-Taper Stems EQ Knobs**: Adds a smooth logarithmic taper curve on `Treble` / `Mid` / `Bass` knobs specifically when `Stems Level` mode is active (`0.5` exact center detent, no hard snap around 12 o'clock, balanced `12:00 -> 9:00 -> 7:00` attenuation), while keeping normal EQ mode 100% stock identity.
  - **Stems EQ 旋钮对数音频曲线**：仅在切换至 `Stems Level` 模式时对高/中/低音旋钮启用平滑对数衰减曲线（12 点钟位精确零点且无死区吸附），常规 EQ 模式保持 100% 原厂线性响应。
- **Configurable `FX Select Popup` & `FX Knob Sensitivity`**: Configure FX selection overlay auto-close timeout (`Manual`, `1.5s`, `3s`, `5s`, `8s`) and hardware FX encoder step speed (`Slowest` to `Fastest`).
  - **可调 FX 弹窗超时与旋钮灵敏度**：支持自定义 FX 选择浮窗自动关闭时间（手动 / 1.5s / 3s / 5s / 8s）及旋钮步进灵敏度（最慢到最快）。

#### Controller Pad Mode / 打击垫模式扩展
- **Beat Jump Pad Bank across all 16 device models (default `Off`)**: `Control Center -> Layout -> Beat Jump Pad Bank` (copied across devices via Settings Copy) is now available on every supported board:
  - `Mixstream Pro / Pro+ / Pro Go`: toggles the on-screen Beat Jump bank (preserving Saved Views `#166`).
  - All 13 non-Mixstream boards (`SC5000 / SC5000M / SC6000 / SC6000M / PRIME 4 / PRIME 4+ / PRIME 2 / PRIME GO / PRIME GO+ / SC LIVE 2 / SC LIVE 4 / PRIME 4 G2 / SYSTEM ONE`): unlocks hardware `Shift + LOOP` Beat Jump pad mode (pad 1 = `JumpBack`, pad 2 = `JumpForward`, pads 3–8 unlit/inactive, per-deck state, clean exit & restart reset, `ActionPadSimpleLed` on SC LIVE 2, `AK01` OLED `JUMP -`/`JUMP +` on SYSTEM ONE, `QuadPads` + `QuadPadRGBLed` on PRIME 4 G2), without modifying Saved Views.
  - **全 16 款机型支持 Beat Jump 打击垫模式（默认关闭）**：`Mixstream` 系列保持屏幕 Beat Jump 面板与预设视图联动；其余 13 款机型全面开放硬件 `Shift + LOOP` Beat Jump 模式（打击垫 1 后跳、打击垫 2 前跳，按单 Deck 状态独立保持，适配 SC LIVE 2 单色双位 LED、SYSTEM ONE OLED 标签及 PRIME 4 G2 四区 RGB 垫）。

#### Storage, Performance, Power, Audio & Resident Memory / 存储、性能、功耗、音频与内存优化
- **Read-only APFS support on Gen-1 hardware (`PR #364`)**: Static ARM `apfs-fuse` (`edisksd` hook `libedisksd-hook.so`) mounts macOS APFS USB/SD drives read-only (`ro,nosuid,nodev`) on Gen-1 players/all-in-ones with safe unplug cleanup and pre-visibility library import.
  - **一代机原生只读 APFS 驱动挂载（`PR #364`）**：通过静态 ARM `apfs-fuse` 支持一代硬件以只读模式安全挂载 macOS APFS 格式化 U 盘/SD 卡及热拔出清理。
- **Native Calibrated Inverse-RIAA PHONO Output (`SC5000 / SC5000M / SC6000 / SC6000M`)**: Independent per-layer `phono_a` / `phono_b` (`Line`, `2 mV`, `5 mV`, `10 mV`, `20 mV`, `5 mV` default on enable, boots in `Line` with fail-closed `PHONO -> LINE` confirmation + `100 ms` safety mute) on primary DAC `card 0 / dev 0`, keeping Bluetooth & Live Stream pre-PHONO Line level.
  - **一代独立播放器校准逆 RIAA PHONO 输出**：为 `SC5000 / SC5000M / SC6000 / SC6000M` 的 A/B 层提供独立校准级 PHONO 电平输出（默认开机 `Line`，启用默认 `5 mV`，切回 `Line` 强制确认并静音保护，蓝牙与直播推流不受影响）。
- **Boot Speed, SQLite Internal `mmap` & Low-Latency Idle Tuning**: Faster Gen-1 / Gen-2 boot path across all 16 boards; `inotify`+`poll()` wakeup reduction and lazy FX `.bss`; `PRAGMA main.mmap_size` strictly limited to verified internal storage (`mmap_size=0` forced on removable USB/SD to avoid `SIGBUS` on hot-unplug); bounds-safe SQL matchers; QML `X-UI-Digest` poll throttling.
  - **开机加速与安全存储优化**：全 16 机型启动提速、降低后台唤醒与延迟，并将 SQLite `mmap` 严格限制于内部存储，彻底杜绝可移动介质热拔出引发的 `SIGBUS`。
- **Battery, Thermal Hysteresis & Stock Wi-Fi `power_save` Restoration**: Thermal hysteresis and immediate Pro DJ Link peer-expiry status stop, while restoring stock Wi-Fi `power_save` handling and keeping `eth0`/`wlan0` ARP isolation.
  - **续航、温控迟滞与原厂 Wi-Fi 功耗策略恢复**：在保持有线/无线接口 ARP 隔离与快速停效的前提下，优化温控迟滞并恢复原厂 Wi-Fi `power_save` 处理以改善便携机型续航与发热。
- **3-in-1 `stream-sync` Go Daemon (`GOMEMLIMIT=48MiB`)**: Consolidates resident Go background workers (`stream-sync`, embedded `deemixd`, feature-gated Pro DJ Link) into a single idle-zero-allocation process with clean legacy service cleanup on upgrade.
  - **三合一 `stream-sync` 驻留守护进程合并**：将常驻 Go 服务整合为单进程按需分配架构，空闲内存零额外驻留，显著降低一代与二代设备内存占用。

---

### Verification & Release Gates / 验证与发布门禁

All 3 Gen-1 release gates ran on the built images with `GATE_RELEASE_TAG=v5.3.0.5-r2`:
- `SC5000`: **`200 PASS, 6 INFO, 0 FAIL`** (`audit: 66 files, 0 FAIL, 8 WARN`)
- `SC6000`: **`200 PASS, 6 INFO, 0 FAIL`** (`audit: 66 files, 0 FAIL, 8 WARN`)
- `PRIME4`: **`200 PASS, 6 INFO, 0 FAIL`** (`audit: 66 files, 0 FAIL, 8 WARN`)
- Ed25519 signature (`SHA256SUMS.txt.sig`) + `SHA256SUMS.txt` (`a2d1256502ef3bdcc5985b961b87fc6a160043e1a07c35d03fbe0301b864f509`, `29/29` verified), splash frames (`5.3.0.5`), and Gen-2 `SCLIVE4` bundle checks passed.

---

### Install & Verify / 安装与验签

1. Prefer **`EngineX-Installer-5.3.0.5-*`** for guided Gen-1 `.img` flashing and Gen-2 Data Bundle setup.
2. Verify downloads manually before flashing:
   ```sh
   sha256sum -c SHA256SUMS.txt
   ```
   Or verify Ed25519 signature binding to exact tag `v5.3.0.5-r2`:
   ```sh
   go run ./cmd/enginex-sign --verify --tag v5.3.0.5-r2 SHA256SUMS.txt
   ```

---

### Artifact SHA-256 Checksums / 发布文件校验和

| Artifact | SHA-256 |
|---|---|
| `MIXSTREAMPRO-5.3.0.5-EngineX-OS-Numark-Mixstream-Pro-NH08-Update.img` | `8b045b3ba6a3d3122c5fdf9ee60b1c5e0ee9b1dd14f94e2fb3430219b310b222` |
| `MIXSTREAMPROGO-5.3.0.5-EngineX-OS-Numark-Mixstream-Pro-Go-NH10-Update.img` | `43eb521c539ec8952e9d110a2083a29b37c74845a7cf6c4b74121c1fb5fd73db` |
| `MIXSTREAMPROPLUS-5.3.0.5-EngineX-OS-Numark-Mixstream-Pro-Plus-NH08S-Update.img` | `9b4e5796fb4240942172865b1c8c9b2bfcc12d4194c9f013000df45f0613c23b` |
| `PRIME2-5.3.0.5-EngineX-OS-Denon-PRIME-2-JC16-Update.img` | `8b045b3ba6a3d3122c5fdf9ee60b1c5e0ee9b1dd14f94e2fb3430219b310b222` |
| `PRIME4-5.3.0.5-EngineX-OS-Denon-PRIME-4-JC11-Update.img` | `8b045b3ba6a3d3122c5fdf9ee60b1c5e0ee9b1dd14f94e2fb3430219b310b222` |
| `PRIME4G2-5.3.0.5-EngineX-OS-Denon-PRIME-4-G2-JP24-Update.img` | `de75c68e66625aa0a9130d14a6448cbbb7fedecf5fadbd2f28a378bc19fcc8cd` |
| `PRIME4PLUS-5.3.0.5-EngineX-OS-Denon-PRIME-4-Plus-JC11S-Update.img` | `6cbe7aab2c61dadd9ac6a81462fd8874982da973873b358777f74601a3baab30` |
| `PRIMEGO-5.3.0.5-EngineX-OS-Denon-PRIME-GO-JP11-Update.img` | `8a2ef542715dc4d93cae0889c9202152e1a1660bef601e9db63d164ea4483649` |
| `PRIMEGOPLUS-5.3.0.5-EngineX-OS-Denon-PRIME-GO-Plus-JP11S-Update.img` | `a72b215ab0c6774cc056354b5577256a5d71c4192e1e060f790468dbc13758c0` |
| `SC5000-5.3.0.5-EngineX-OS-Denon-SC5000-Prime-JP07-Update.img` | `8a2ef542715dc4d93cae0889c9202152e1a1660bef601e9db63d164ea4483649` |
| `SC5000M-5.3.0.5-EngineX-OS-Denon-SC5000M-Prime-JP08-Update.img` | `8a2ef542715dc4d93cae0889c9202152e1a1660bef601e9db63d164ea4483649` |
| `SC6000-5.3.0.5-EngineX-OS-Denon-SC6000-Prime-JP13-Update.img` | `35f860dcbb82f350a06908c30ea239b129c5a01fe61bff2d7554647be7e86b3d` |
| `SC6000M-5.3.0.5-EngineX-OS-Denon-SC6000M-Prime-JP14-Update.img` | `35f860dcbb82f350a06908c30ea239b129c5a01fe61bff2d7554647be7e86b3d` |
| `SCLIVE2-5.3.0.5-EngineX-OS-Denon-SC-LIVE-2-JP20-Update.img` | `d2943bbd2536afc96973922ae4a968f4062e4b0c712b85fbf84c0c379348a272` |
| `SCLIVE4-5.3.0.5-EngineX-OS-Denon-SC-LIVE-4-JP21-Update.img` | `ddf4a7c8475cdef18b46e059c7ddc29e87d485ae3105928e9d67504c72d748b3` |
| `SYSTEMONE-5.3.0.5-EngineX-OS-Rane-SYSTEM-ONE-RMZ2-Update.img` | `de9aa030c1e639869d1b8d04821301a1291c46837d03be74ae6645849b006008` |
| `MIXSTREAMPROGO-5.3.0.5-EngineX-OS-Data-Bundle.tar.gz` | `3335f649ffdb30c21555367f8389386c00f07ffef150a2d9678c99e49e7f805e` |
| `MIXSTREAMPROPLUS-5.3.0.5-EngineX-OS-Data-Bundle.tar.gz` | `7787198705319bae6ae8c0acb2a443082a6cdc92aedfe60f07742827353cfc85` |
| `PRIME4G2-5.3.0.5-EngineX-OS-Data-Bundle.tar.gz` | `000249b88f80a24fd728a6e7752324d515f46319e2a21ed5ecbabdb4e62d8468` |
| `PRIME4PLUS-5.3.0.5-EngineX-OS-Data-Bundle.tar.gz` | `69a3f592e19d0540fe4e716dd05eb26e148448b9c9a9d62f41d5f62e2c65bebb` |
| `PRIMEGOPLUS-5.3.0.5-EngineX-OS-Data-Bundle.tar.gz` | `390976e45e049fe30f644c1316715fc30b8bca1b071cd668e5892b0367edadbd` |
| `SCLIVE2-5.3.0.5-EngineX-OS-Data-Bundle.tar.gz` | `2d21e62005e94bc5a4c9ba4645eb9109b344e720d6d8a18f0ea982dad9f7800f` |
| `SCLIVE4-5.3.0.5-EngineX-OS-Data-Bundle.tar.gz` | `2ef30c6b3175a68da1f11ed285e9bf83685279ab5a81f783c57a62413184e9a2` |
| `SYSTEMONE-5.3.0.5-EngineX-OS-Data-Bundle.tar.gz` | `d7f5d5857082766f2b31618d4735a286bed48ecdf7e096891534776f84839579` |
| `EngineX-Installer-5.3.0.5-linux-amd64.tar.gz` | `d55136d2d34208075f8f5cea5eac40abcbe358b7a5ab8810be91ca1cf1423944` |
| `EngineX-Installer-5.3.0.5-macos-amd64.zip` | `705016b48e9497f2c180cf8706b67c88edb963cdcdfb492ecd2bf08d35ed49de` |
| `EngineX-Installer-5.3.0.5-macos-arm64.zip` | `8ac4ca4914608b7aa962ef27068a555cfe887ea3a7d78430a833d643fb862eb6` |
| `EngineX-Installer-5.3.0.5-windows-amd64.zip` | `56fff12ea5a6c7e876845ec7a547198b98fce2bd0d227e84026c757c105106d5` |
| `RELEASE-TAG.txt` | `a6b5ea3e59b65991a2acaa568127d6254d20ab1bee8dabad80e84b9726f5450f` |
| `SHA256SUMS.txt` | `a2d1256502ef3bdcc5985b961b87fc6a160043e1a07c35d03fbe0301b864f509` |
| `SHA256SUMS.txt.sig` | `b3bdc6bbdc92fd6bec3202427a5c9613e71042da0badeba0c00a4a4c08e9f3ba` |
