<div align="center">

<img src="./docs/assets/hero-banner-zh-CN.svg" alt="EngineX OS 5.4.0.1" width="100%">

<br>

<a href="./README.md"><img src="https://img.shields.io/badge/English-30363d?style=for-the-badge" alt="English"></a>
<a href="./README.zh-CN.md"><img src="https://img.shields.io/badge/%E7%AE%80%E4%BD%93%E4%B8%AD%E6%96%87-00e676?style=for-the-badge" alt="简体中文"></a>
<a href="./README.zh-TW.md"><img src="https://img.shields.io/badge/%E7%B9%81%E9%AB%94%E4%B8%AD%E6%96%87-30363d?style=for-the-badge" alt="繁體中文"></a>

<br>

**[核心功能](#features)** · **[下载与安装](#install)** · **[实机画面](#gallery)** · **[性能对比](#benchmarks)** · **[赞赏支持](#sponsor)**

**在线使用文档**：<https://enginexdj.com> · **路线图**：<https://enginexdj.com/#roadmap>

</div>

<br>

**EngineX OS 5.4.0.1** 是基于官方 Engine OS 5.4.0 构建的定制系统，支持天龙 Denon DJ、Numark 与 Rane 共 16 款独立设备：

| 世代 | 架构 | 机型（板号） |
| :--- | :--- | :--- |
| 一代机，8 款 | 32 位（ARM） | `SC5000 Prime`（JP07）· `SC5000M Prime`（JP08）· `PRIME GO`（JP11）· `SC6000 Prime`（JP13）· `SC6000M Prime`（JP14）· `PRIME 4`（JC11）· `PRIME 2`（JC16）· `Mixstream Pro`（NH08） |
| 二代机，6 款 | 32 位（ARM） | `PRIME 4+`（JC11S）· `PRIME GO+`（JP11S）· `SC LIVE 2`（JP20）· `SC LIVE 4`（JP21）· `Mixstream Pro Go`（NH10）· `Mixstream Pro+`（NH08S） |
| 二代机，2 款 | 64 位（ARM64） | `PRIME 4 G2`（JP24）· `Rane SYSTEM ONE`（RMZ2） |

16 款机型统一使用 `*-Update.img` 升级包。一代机直接用 U 盘刷入；二代机首次连接电脑运行一次 `EngineX-Installer` 解锁 `.img` 升级链，之后同样用 U 盘或屏幕在线更新（见[如何安装与升级](#install)）。

---

<a id="features"></a>

## 核心功能

- **4 轨 Stems 分轨**：在本地、rekordbox 文件夹或流媒体曲目上向左滑即可拆出人声、旋律、贝斯、鼓组四轨并归入 `Stems` 列表（对流媒体曲目拆分轨优先使用空闲碟机，不覆盖已预备曲目）。可通过打击垫或通道 EQ 旋钮（`配置 → 播放 → 分轨 EQ 模式` 或 `Shift + Cue`）控制，支持本机频谱分轨（基础音质）或局域网电脑运行 `htdemucs` 高音质分轨（`PRIME 4 G2` 与 `SYSTEM ONE` 在本地与流媒体曲目上均使用官方 Stems Pro 并开启 `分轨 EQ 模式`）。
- **7 大流媒体音源与 WebDAV/NAS**：音源菜单内置 TIDAL、网易云音乐、Spotify、Deezer、SoundCloud、Beatport 与 `Apple Music (EngineX)`（保留原厂 `Apple Music`），支持手机扫码登录、FLAC / 320 kbps 音质切换（`设置 → 服务 → 流媒体音质`）、分平台缓存、跨音源搜索 `配置 → 曲库 → OmniSource（在流媒体中显示 U 盘/SD）` 与全机型歌单排序按钮。`设置 → 服务 → 云端` 管理多组 `WebDAV` 与 `NAS` 服务器（各自独立列于 `来源` 并跨 Engine Link 共享），`设置 → 设备 → 从另一台设备复制登录信息` 可凭 `设备代码` 在碟机间复制登录与服务器。
- **Rekordbox U 盘直读与 Pro DJ Link**：直读 rekordbox 5/6/7 U 盘（`FAT32`、`exFAT`、`NTFS` 与 Mac `HFS+` 读写；不支持 `APFS`），插盘即显示 `Device Library` 歌单并在播放期间后台完成 `OneLibrary` 导入，封面原位直读不拷贝，支持 Hot Cue / Memory Cue / Loop 自动写回、`曲目信息` 编辑 `Genre` / `Label` / `Comment`、`三个文件夹` 各目录顶部显示 `Stems` 行，以及 `配置 → 曲库 → rekordbox 曲库视图`（`三个文件夹` / `合并曲库` / `Device Library` / `OneLibrary`）。`设置 → 服务 → Pro DJ Link` 支持与 CDJ、XDJ-AZ 及电脑 rekordbox 7（`Export` 开 `LINK`）互联、按需加载拍线与 Cue、共享 USB/SD、交接 `MASTER` 并在影子轨或一体机 `线路输入` 通道显示波形。
- **联机视图、波形与四语界面**：`布局 → ENGINEX 视图预设 → 显示联机碟机`（`关 / 开`）切换独立播放机的联机视图：开启后原厂 `布局 → 演出布局 → 碟机`（`2 轨` / `4 轨`）与 `波形`（`2 条波形` / `4 条波形`）相互独立（`2 轨 + 2 条波形` 为双碟机配对，`4 轨 + 2 条波形` 显示四条曲目标题与两条大波形，`4 轨 + 4 条波形` 显示四条波形，所有双路波形下两台均把第 1 轨放在上方），`碟轨角色` 在 `2 轨` 下提供 `自动 / 1 / 2`、在 `4 轨` 下提供全部 7 项，`显示联机碟机` 下方提示会标明本机所用碟轨，两台选同一轨时双方都会警告（配 `显示一体机` / `共享碟轨`；4 轨一体机使用 `联机视图` `原厂 / 线路输入`）。提供 `视图 1`–`视图 5`、`界面缩放`、`热标拍数倒数`、`双栏浏览`（显示 `流派`，或当前排序的 `年份`/`添加日期`/`备注`）、`节拍跳跃打击垫`（独立播放机 `Shift + LOOP`，默认关闭）、`Denon` / `RGB` / `3-Band` 波形（`配置 → 显示 → 波形样式`）与四语切换（`设置 → 设备 → 语言`）。
- **音频、拔盘保护与 Web 控制台**：内置 `配置 → 安全 → 设备拔出保护`（`强行弹出` 或热拔时继续播完已缓存的 150 MiB 内本地曲目）、`0dB 防破音软限幅`、`自动增益`、`推子回音`、`PRIME 4 G2` `反转交叉推子`（`设置 → 混音台`）、`PRIME 4` `(PX)` 效果、通道 `FILTER` `先锋风格效果 (Color FX)`、双击效果 `Frequency` 归零 `All Bands`、`SC LIVE 2/4` 屏幕效果路由目标徽章、`先锋效果延时模式 (PX)`、`智能同步`、21 项 DSP 保护、1 Gbps 网口与 `:8080` 控制台（Wi-Fi 传歌、丢歌重定位、Icecast WAV / Shoutcast AAC `直播推流`、`音频欠载（xrun）` 与含 `minimal-club-mode` 的 Mod 中心）。

DMX Studio 可选的 MaestroDMX 集成通过 OSC 跟随带标记的曲目。音频、以太网、DMX 和可选的 Xone:96 MIDI 接线见 [MaestroDMX 设置指南](docs/mods/src/dmx-studio/README.md#maestrodmx-setup)。

---

## 5.4.0.1 更新内容（基于官方 Engine OS 5.4.0）

- **官方 Engine OS 5.4.0 底座**：全系 16 款机型升级至官方 Engine OS `5.4.0`（`5.4.0`、`5.4.0-sclive4`、`5.4.0-az04`），安装器要求原厂 `5.4.0+`，彻底清理不再维护的 `5.0.4` 与 `5.3.0` 旧兼容代码。
- **采纳官方高频修复，移除 `#172` 高频补偿**：官方 5.4.0 原生切换至 32-tap Kaiser Sinc `FFmpegResampler`，直接消除旧版 `48 → 96 kHz` Catmull-Rom 高频滚降；移除 EngineX 的 `#172` Hi-Fi Output 补偿开关与 DSP（旧 `settings.conf` 中的 `hifi_output=1` 会被静默忽略，升级零报错）。
- **内存与实时音频路径精简**：移除仅 5.0.4 使用的主总线 Echo Out、主总线 Pioneer FX 死代码及 `#172` 补偿链路，32 位（armhf）钩子的 `mlockall` 常驻 BSS 从 **`56.8 MiB` 降至 `41.5 MiB`**（净省约 `15.3 MiB` 物理内存），同时完整保留每通道 Color FX（Sweep FX / `FILTER` 旋钮）、PRIME 4 Beat FX 选型与原生 Transition FX。
- **rekordbox 按需模式拍线/Cue 偏移重填与 M4A 编辑列表修复（#318）**：在 `5.3.0.5` r1 或 r2 下以按需模式使用过的 rekordbox U 盘，升级后仍会保留旧的拍线、Cue 和 Loop 偏移（LAME CBR MP3、Lavc VBR MP3 与 FFmpeg M4A 约提前 23–26 ms），因为曾加载过的记录不会被重新填充。在 `5.4.0.1` 中首次插入这类 U 盘时，EngineX 会重置所有按旧规则填充的曲目并在下次加载时以修正后的偏移重填；在碟机本机分析过的曲目，以及 DJ 在碟机上改动过拍线、Cue 或 Loop 的曲目均原样保留。以空编辑项开头的 M4A 编辑列表现在也能得到正确的编码器延迟偏移（此前约偏差 23 ms），iTunes 文件仍优先使用 `iTunSMPB`。
- **XDJ-AZ + 双 SC6000 Pro DJ Link / 影子波形修复**：修复连接 XDJ-AZ 共享 U 盘时的影子波形恢复显示与兼容性识别问题。
- **流媒体 Stems 不再占用碟机**：对流媒体曲目点 Stems 不再需要空碟机，不会提示弹出已加载的碟机，不会假装把曲目载入碟机，也不会刷新浏览列表。曲目可以立即载入播放，分轨渲染完成后才切换到 Stems 版本。
- **多服务离线曲库浏览与免重算即时波形**：断网打开 **离线曲库（Offline Library）** 即可直接浏览并加载 Spotify、Deezer、网易云音乐、Apple Music (EngineX)、SoundCloud 与 Beatport 的本地缓存曲目（支持一键切换原厂 `TIDAL（原生离线）`，并修复原厂 TIDAL 行误显其他平台图标）。缓存文件就地写入真实歌曲/歌手/专辑标签（不再显示数字或 Spotify 编号），加载时直接复用既有波形与拍线，无需重新分析。
- **Engine 5.4.0 数据库 Schema `3.0.3`、首次加载转盘封面与一代机 PHONO 唱机输出修复**：完整兼容 Engine 5.4.0 的 `3.0.3` 数据库格式（同时兼容 `3.0.2`）；流媒体加载前同步暂存封面，修复转盘/碟盘屏幕首次加载不显示封面的问题；一代独立播放机 PHONO 唱机输出改为按板卡 ALSA ID（如 SC5000 的 `hw:2` `JP07`）动态绑定内置 DAC，避免被 USB 转盘屏幕与控制器占号而失效。
- **U 盘与 Pro DJ Link 稳定性修复（#372–#378、#381）**：U 盘识别更快，一个卡住的 U 盘不再拖住其他 U 盘或 SD 卡的挂载（#372、#373）；碟机延迟注册时 Deck 2 播放保持稳定（#374）；读不到 Engine 启动时间时也会保留刚缓存的流媒体曲目（#375）；通过 Pro DJ Link 浏览超过 4 万首的 rekordbox 曲库不再丢失第一页，跳过的曲目不再导致分析错位或崩溃，分析缓存限制大小并预留剩余空间（#376–#378）；设置中的 `Show Stems List` 重启后保留，重新导出已有的 rekordbox U 盘（含按需模式）会同步更新后的 Cue 点，同时保留在碟机上分析过的曲目和在碟机上做的修改（#381）。
- **打击垫、Beat Jump、Cue 显示与 Mixstream Pro 全面升级（#381）**：
  - **Hot Cue 模式直触 Hot Cue Loop**：在 Hot Cue 打击垫模式下直接触发与管理 Hot Cue Loop（激活时打击垫 LED 随拍闪烁，Shift+打击垫同步删除），普通 Hot Cue 与无关 Memory Loop 保持原厂行为。
  - **Cue 编号与 Mixstream Pro 波形扩容**：收紧 Mixstream Pro 打击垫栏上下留白以放大滚动波形；无自定义备注时显示 `Cue N` / `Loop N` 并在 Hot Cue Loop 垫上显示循环图标；概览波形 Cue 标记下方新增紧凑 `1`–`8` 数字编号徽章。
  - **Beat Jump 弹出调节与 Mixstream 碟轨快捷位**：点击 Beat Jump 数值弹出 5 秒自动关闭的 `×1/2` / `×2` 浮层；Mixstream Pro 在碟轨栏新增可配置快捷位（默认 `SLIP` 开关，可切换为内联 `Beat Jump ×1/2 ×2` 或关闭）。
  - **Mixstream Pro 解锁全部 26 种 Beat FX 与左下角选效弹窗**：为 Mixstream Pro / Pro+ / Pro Go 解锁全部 26 种 Engine Beat FX，点击左下角 `EFFECT` 即可呼出完整效果列表与 4 槽位栏，一键绑定到 4 个物理 FX 按键。
  - **Roll 隐藏三连音与自定义 Pad Mode 按键 1–4**：新增 `隐藏 Roll 三连音 (1/4T, 1/2T)` 开关（重启后切换为纯 `1/32`–`4` 拍直拍），并支持在碟机设置与 Web 控制台自定义 4 个打击垫模式键（默认 / Hot Cue / Saved Loop / Auto Loop / Roll / Slicer / Slicer Loop / Sampler / Stems / Beat Jump）。
- **Wi-Fi 与网络调优**：优化系统网络栈与 Wi-Fi 参数，改善在线流媒体与远程同步传输表现。
- **Stems 纯开源加速（Plan A）**：升级开源分轨管线与 `aac2` 编码支持（纯开源实现，绝不捆绑、提取、分发或硬编码下载专有 inMusic / zplane `stems-processor` 二进制或模型权重）。
- **发布产物精简与二代 5.4.0 BuildID 安全校验（#215）**：彻底退役 legacy `*-Data-Bundle.tar.gz`，精简为 20 个干净发布工件（16 个 `*-Update.img` + 4 个 `EngineX-Installer`）；二代机启动激活新增 5.4.0 BuildID 安全校验。

---

<a id="gallery"></a>

## 实机画面

<table>
<tr>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-CN/12-4deck-shadow.png" width="100%" alt="四轨联机与影子波形"><br>
<b>四轨联机视图与影子波形</b><br>
<sub>本机双层音轨配合另一台播放器的实时影子轨</sub>
</td>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-CN/22-paired-player.png" width="100%" alt="双碟机配对 2 轨视图"><br>
<b>双碟机配对 2 轨视图（SC5000 / SC6000）</b><br>
<sub>本机当前 Layer 在上，配对碟机当前 Layer 在下</sub>
</td>
</tr>
<tr>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-CN/01-deck-stems-official-pads.png" width="100%" alt="4 轨 Stems 播放"><br>
<b>4 轨 Stems 分轨与 3-Band 波形</b><br>
<sub>主界面显示 Vocal、Melody、Bass、Drums 分轨控制</sub>
</td>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-CN/02-library-native-stems-list.png" width="100%" alt="曲库 Stems 列表"><br>
<b>曲库侧边栏 Stems 列表</b><br>
<sub>已分轨曲目归入侧边栏歌单</sub>
</td>
</tr>
<tr>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-CN/03-sources-5-streaming-platforms.png" width="100%" alt="7 大流媒体音源"><br>
<b>音源菜单内置 7 大流媒体</b><br>
<sub>TIDAL · 网易云 · Spotify · Deezer · SoundCloud · Beatport · Apple Music (EngineX)</sub>
</td>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-CN/04-streaming-qr-login.png" width="100%" alt="手机扫码登录"><br>
<b>手机二维码登录</b><br>
<sub>手机扫码登录账号并同步歌单</sub>
</td>
</tr>
<tr>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-CN/08-control-center.png" width="100%" alt="控制中心"><br>
<b>下拉控制中心</b><br>
<sub>量化、智能搓碟、波形样式与智能同步开关</sub>
</td>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-CN/11-layout-manager.png" width="100%" alt="布局页视图 1–5"><br>
<b>布局页（视图 1–5 与 EngineX 视图预设）</b><br>
<sub>视图 1–5、热标拍数倒数、界面缩放、双栏浏览、节拍跳跃打击垫、显示联机碟机与共享碟轨</sub>
</td>
</tr>
<tr>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-CN/05-streaming-playlists-bpm-swipe.png" width="100%" alt="流媒体歌单 BPM 与调性"><br>
<b>BPM 与调性预览 + 左滑拆 Stems</b><br>
<sub>加载前查看 BPM 与调性，向左滑拆分轨</sub>
</td>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-CN/06b-preferences-device.png" width="100%" alt="设备设置"><br>
<b>设备设置菜单</b><br>
<sub>语言、打击垫亮度、电源、复制设置、复制登录信息与高速 SD 卡模式</sub>
</td>
</tr>
<tr>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-CN/06-preferences-enginex-github-update.png" width="100%" alt="屏幕在线升级"><br>
<b>设置 → 关于 / 更新：屏幕在线升级</b><br>
<sub>点击屏幕“更新”按钮下载并安装新版本</sub>
</td>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-CN/07-bluetooth-audio.png" width="100%" alt="蓝牙音频输入与输出"><br>
<b>蓝牙音频输入与输出</b><br>
<sub>连接手机播放或将碟机声音输出到蓝牙音箱</sub>
</td>
</tr>
</table>

---

<a id="benchmarks"></a>

## 性能与占用对比（SC5000 实测）

| 对比项 | 官方原厂 / 旧版 | `EngineX OS 5.4.0.1`（SC5000 实测） | 实际效果 |
| :--- | :--- | :--- | :--- |
| **刷机后内置存储占用** | 旧版残留约 `243 MB` | **核心与界面 `17.2 MB`**（含文件系统驱动共 `45.6 MB`） | 腾出约 `200 MB` 内置存储 |
| **空闲可用内存（总 `2 GB`）** | `~680 – 780 MB` | **`1,042 MB` 可用**（后台服务合计 `29.2 MB`） | 多留出 `~260 MB` 可用内存 |
| **Rekordbox U 盘读取耗时** | 首次约 `8 分钟`，重插 `15–24 秒` | **首次插盘 `< 2 秒`**，再次插盘 **`0.03 秒`** | 插入 Rekordbox U 盘即可播放 |
| **Hook 常驻内存（`mlockall` BSS）** | `56.8 MiB`（旧版 EngineX armhf） | **`41.5 MiB`**（armhf） | 净省约 `15.3 MiB` 物理内存；采纳官方 5.4.0 32-tap Kaiser Sinc 重采样 |
| **有线网口速度** | 限制在 `100 Mbps` | **`1 Gbps`** 全双工（Wi-Fi 约 `9–10 MB/s`） | 有线网络传歌更快 |

---

<a id="install"></a>

## 如何安装与升级

### 1. 命令行安装器 `EngineX-Installer`（全系 16 款——原厂二代机首次必用一次）

- [Windows 10/11 x64](https://github.com/Cd1s/EngineX-OS/releases/latest/download/EngineX-Installer-5.4.0.1-windows-amd64.zip)
- [macOS Apple Silicon](https://github.com/Cd1s/EngineX-OS/releases/latest/download/EngineX-Installer-5.4.0.1-macos-arm64.zip)
- [macOS Intel](https://github.com/Cd1s/EngineX-OS/releases/latest/download/EngineX-Installer-5.4.0.1-macos-amd64.zip)
- [Linux x86_64](https://github.com/Cd1s/EngineX-OS/releases/latest/download/EngineX-Installer-5.4.0.1-linux-amd64.tar.gz)

解压后在终端运行 `Install-EngineX.bat`（Windows）、`Install-EngineX.command`（macOS）或 `./install-enginex.sh`（Linux）。安装器自动发现局域网内或处于 USB 固件更新模式的碟机，校验 `SHA256SUMS.txt.sig` 签名并原生刷入 `*-Update.img`，无需安装 Python、fastboot、libusb 或 WSL（Windows 按提示自动绑定微软签名 WinUSB 驱动；Linux USB 访问可能需要 `sudo`）。
**注意**：原厂二代机请先用 Engine DJ 官方更新工具升级到官方 Engine OS 5.4.0 或更新版本（在 `设置 → 关于 / 更新` 查看版本号：安装器要求原厂 `5.4.0+` 并在旧原厂系统上直接停止，二代机启动激活也会执行 5.4.0 BuildID 安全校验），拔下 U 盘与 SD 卡，并在碟机正常运行时备份数据——二代机首次通过 USB 解锁会清空内置存储（若已开启 root SSH，走局域网安装会保留）。`PRIME 4 G2` 与 `SYSTEM ONE` 在 USB 写入完成后需按电源键关机再开机。刷写过程中切勿断电或拔线。

### 2. 一代机——U 盘直接刷入（`*-Update.img`）

下载对应机型的 `*-Update.img`，不改名复制到 FAT32 或 exFAT U 盘根目录，插入碟机后打开 **设置 → 关于 / 更新 → 固件更新模式 → 选项 → USB/SD**：

- **Denon DJ SC5000 Prime**：[`SC5000-5.4.0.1-EngineX-OS-Denon-SC5000-Prime-JP07-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/SC5000-5.4.0.1-EngineX-OS-Denon-SC5000-Prime-JP07-Update.img)
- **Denon DJ SC5000M Prime**：[`SC5000M-5.4.0.1-EngineX-OS-Denon-SC5000M-Prime-JP08-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/SC5000M-5.4.0.1-EngineX-OS-Denon-SC5000M-Prime-JP08-Update.img)
- **Denon DJ SC6000 Prime**：[`SC6000-5.4.0.1-EngineX-OS-Denon-SC6000-Prime-JP13-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/SC6000-5.4.0.1-EngineX-OS-Denon-SC6000-Prime-JP13-Update.img)
- **Denon DJ SC6000M Prime**：[`SC6000M-5.4.0.1-EngineX-OS-Denon-SC6000M-Prime-JP14-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/SC6000M-5.4.0.1-EngineX-OS-Denon-SC6000M-Prime-JP14-Update.img)
- **Denon DJ PRIME 4**：[`PRIME4-5.4.0.1-EngineX-OS-Denon-PRIME-4-JC11-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/PRIME4-5.4.0.1-EngineX-OS-Denon-PRIME-4-JC11-Update.img)
- **Denon DJ PRIME 2**：[`PRIME2-5.4.0.1-EngineX-OS-Denon-PRIME-2-JC16-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/PRIME2-5.4.0.1-EngineX-OS-Denon-PRIME-2-JC16-Update.img)
- **Denon DJ PRIME GO**：[`PRIMEGO-5.4.0.1-EngineX-OS-Denon-PRIME-GO-JP11-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/PRIMEGO-5.4.0.1-EngineX-OS-Denon-PRIME-GO-JP11-Update.img)
- **Numark Mixstream Pro**：[`MIXSTREAMPRO-5.4.0.1-EngineX-OS-Numark-Mixstream-Pro-NH08-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/MIXSTREAMPRO-5.4.0.1-EngineX-OS-Numark-Mixstream-Pro-NH08-Update.img)

### 3. 二代机——统一 `*-Update.img` 与屏幕在线升级（OTA）

二代机先升级到官方 Engine OS `5.4.0+` 并用 `EngineX-Installer` 解锁一次后（或已在已解锁的 EngineX 上运行），即可将下方 `*-Update.img` 放入 FAT32/exFAT U 盘升级，或在联网后点 **设置 → 关于 / 更新 → 更新** 在线升级（`5.4.0.1` 已彻底退役 legacy `*-Data-Bundle.tar.gz`，#215；Release 精简为 20 个统一工件：`16` 个 `*-Update.img` + `4` 个 `EngineX-Installer`）：

- **Denon DJ SC LIVE 4**：[`SCLIVE4-5.4.0.1-EngineX-OS-Denon-SC-LIVE-4-JP21-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/SCLIVE4-5.4.0.1-EngineX-OS-Denon-SC-LIVE-4-JP21-Update.img)
- **Denon DJ SC LIVE 2**：[`SCLIVE2-5.4.0.1-EngineX-OS-Denon-SC-LIVE-2-JP20-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/SCLIVE2-5.4.0.1-EngineX-OS-Denon-SC-LIVE-2-JP20-Update.img)
- **Denon DJ PRIME 4+**：[`PRIME4PLUS-5.4.0.1-EngineX-OS-Denon-PRIME-4-Plus-JC11S-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/PRIME4PLUS-5.4.0.1-EngineX-OS-Denon-PRIME-4-Plus-JC11S-Update.img)
- **Denon DJ PRIME GO+**：[`PRIMEGOPLUS-5.4.0.1-EngineX-OS-Denon-PRIME-GO-Plus-JP11S-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/PRIMEGOPLUS-5.4.0.1-EngineX-OS-Denon-PRIME-GO-Plus-JP11S-Update.img)
- **Numark Mixstream Pro+**：[`MIXSTREAMPROPLUS-5.4.0.1-EngineX-OS-Numark-Mixstream-Pro-Plus-NH08S-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/MIXSTREAMPROPLUS-5.4.0.1-EngineX-OS-Numark-Mixstream-Pro-Plus-NH08S-Update.img)
- **Numark Mixstream Pro Go**：[`MIXSTREAMPROGO-5.4.0.1-EngineX-OS-Numark-Mixstream-Pro-Go-NH10-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/MIXSTREAMPROGO-5.4.0.1-EngineX-OS-Numark-Mixstream-Pro-Go-NH10-Update.img)
- **Denon DJ PRIME 4 G2**：[`PRIME4G2-5.4.0.1-EngineX-OS-Denon-PRIME-4-G2-JP24-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/PRIME4G2-5.4.0.1-EngineX-OS-Denon-PRIME-4-G2-JP24-Update.img)
- **Rane SYSTEM ONE**：[`SYSTEMONE-5.4.0.1-EngineX-OS-Rane-SYSTEM-ONE-RMZ2-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/SYSTEMONE-5.4.0.1-EngineX-OS-Rane-SYSTEM-ONE-RMZ2-Update.img)

### 4. 恢复官方固件与可选电脑端服务

- **恢复官方 Engine OS 5.4.0**：先让碟机启动一次 `5.4.0.1` 并连入与电脑相同的局域网，运行 `Restore-Official-Firmware.bat` / `.command` / `.sh`（`enginex-installer --restore-stock`）。一代机先确认清理缓存，拔下含更新文件的存储设备，进入电脑更新模式（SC5000/SC6000 按住 `MEDIA EJECT + SOURCE + LAYER` 开机；其他一代机按[官方更新说明](https://support.enginedj.com/support/solutions/articles/69000797882)操作），保持供电与 USB 连接直至官方 `5.4.0` 刷入完成；若一代机已卡在原厂 Logo，请先刷入 EngineX 启动一次再恢复。二代机可在 `:8080` 控制台点 `卸载恢复原厂` 或局域网运行 `enginex-installer --uninstall`（保留曲库与设置）。
- **电脑端 Stems 与自建后端（两种模式）**：
  - **模式 A — 一体式服务器**：在 `Debian 12`、`Debian 13` 或 `Ubuntu 24.04`（`amd64`/`arm64`，`systemd`）源码目录运行 `sudo bash deploy/one-click-backend.sh`（默认 `--stems auto`：带 NVIDIA GPU 或至少 `8 GB` 内存时自动选用 `htdemucs`，更小的主机回退到 `hpss`，r2 碟机会跳过仅 `hpss` 的后端并优先用局域网电脑或本机分轨，#238；加 `--stems demucs` 可强制启用 `htdemucs`），同一台主机同时运行登录中继、可选 Apple Music 辅助服务与 Stems 渲染器；只要碟机能访问中继地址，出门演出也能用。用 `enginex-installer --setup-backend` 或 `:8080` 绑定一次即可（默认开启 Quick Tunnel，或加 `--public https://relay.example.com` 接已有 HTTPS 反代）。
  - **模式 B — 拆分部署（轻量中继 + 家用电脑 Stems）**：小主机只跑登录中继与可选 Apple Music 辅助服务：`sudo bash deploy/one-click-backend.sh --stems none`（该模式下中继控制台的 Stems 卡片显示 `离线 / 未连接` 属正常设计；之后不带 `--stems none` 重跑一键脚本即可恢复服务端 Stems，无需重下模型或重置令牌）；同时在同局域网电脑（装好 Python 3）解压安装器并运行 `stems/run-home-worker.command`（macOS 双击）、`./stems/run-home-worker.sh`（macOS/Linux）或 `powershell -ExecutionPolicy Bypass -File .\stems\run-home-worker.ps1`（Windows），打碟期间保持窗口开启，碟机免填 IP 与密码自动发现（仅服务同局域网碟机）。
  - **碟机 Stems 选择与回退顺序**：每首歌按「① 已配置的 `htdemucs` 后端（仅 `hpss`、正忙、`--stems none` 或 5 秒超时则跳过）→ ② 同局域网自动发现的 `htdemucs` 电脑服务 → ③ 本机基础分轨」依次尝试（远程中途断连/卡住会由本机接手完成，#197；状态见 `配置 → 曲库` 与 `设置 → 关于 / 更新`）。
  - **4G/5G 扫码与详情**：手机 4G/5G 扫码登录可在 `http://<deck-ip>:8080` 开启 `Cloudflare Quick Tunnel`（`设置 → 设备 → 远程访问`）或配合上述自建后端；详见 [`deploy/relay-host/README.md`](./deploy/relay-host/README.md)、[在线使用文档](https://enginexdj.com)与 [`CONTRIBUTING.md`](./CONTRIBUTING.md)。

---

<a id="sponsor"></a>

## 赞赏与支持

<table>
<tr>
<td width="33%" align="center" valign="top">
<img src="./docs/assets/sponsor-wechat.jpg" height="260" alt="微信赞赏码"><br>
<b>微信赞赏码</b><br>
<sub>微信扫码赞赏</sub>
</td>
<td width="33%" align="center" valign="top">
<img src="./docs/assets/sponsor-binance-pay.jpg" height="260" alt="Binance Pay 收款码"><br>
<b>币安支付 (Binance Pay)</b><br>
<sub>币安 ID：<code>565380652</code>（0 手续费）</sub>
</td>
<td width="33%" align="center" valign="top">
<img src="./docs/assets/sponsor-evm-usdt.jpg" height="260" alt="USDT EVM 收款码"><br>
<b>USDT / USDC（EVM 链）</b><br>
<sub><code>0x35e0c53dd887b37cd5db0064291f7c5a7442bc91</code></sub>
</td>
</tr>
</table>

<div align="center">
<sub>MIT License · EngineX OS 是独立的开源项目，与 inMusic Brands、Denon DJ、Numark 或 Rane 无关。本仓库不分发任何受版权保护的原厂固件二进制文件。</sub>
</div>
