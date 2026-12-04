<div align="center">

<img src="./docs/assets/hero-banner-zh-TW.svg" alt="EngineX OS 5.4.0.1" width="100%">

<br>

<a href="./README.md"><img src="https://img.shields.io/badge/English-30363d?style=for-the-badge" alt="English"></a>
<a href="./README.zh-CN.md"><img src="https://img.shields.io/badge/%E7%AE%80%E4%BD%93%E4%B8%AD%E6%96%87-30363d?style=for-the-badge" alt="简体中文"></a>
<a href="./README.zh-TW.md"><img src="https://img.shields.io/badge/%E7%B9%81%E9%AB%94%E4%B8%AD%E6%96%87-00e676?style=for-the-badge" alt="繁體中文"></a>

<br>

**[核心功能](#features)** · **[下載與安裝](#install)** · **[實機畫面](#gallery)** · **[效能對比](#benchmarks)** · **[讚賞支持](#sponsor)**

**線上使用文件**：<https://enginexdj.com> · **路線圖**：<https://enginexdj.com/#roadmap>

</div>

<br>

**EngineX OS 5.4.0.1** 是基於官方 Engine OS 5.4.0 建置的客製系統，支援天龍 Denon DJ、Numark 與 Rane 共 16 款獨立設備：

| 世代 | 架構 | 機型（板號） |
| :--- | :--- | :--- |
| 一代機，8 款 | 32 位元（ARM） | `SC5000 Prime`（JP07）· `SC5000M Prime`（JP08）· `PRIME GO`（JP11）· `SC6000 Prime`（JP13）· `SC6000M Prime`（JP14）· `PRIME 4`（JC11）· `PRIME 2`（JC16）· `Mixstream Pro`（NH08） |
| 二代機，6 款 | 32 位元（ARM） | `PRIME 4+`（JC11S）· `PRIME GO+`（JP11S）· `SC LIVE 2`（JP20）· `SC LIVE 4`（JP21）· `Mixstream Pro Go`（NH10）· `Mixstream Pro+`（NH08S） |
| 二代機，2 款 | 64 位元（ARM64） | `PRIME 4 G2`（JP24）· `Rane SYSTEM ONE`（RMZ2） |

16 款機型統一使用 `*-Update.img` 升級包。一代機直接用隨身碟刷入；二代機首次連接電腦執行一次 `EngineX-Installer` 解鎖 `.img` 升級鏈，之後同樣用隨身碟或螢幕線上更新（見[如何安裝與升級](#install)）。

---

<a id="features"></a>

## 核心功能

- **4 軌 Stems 分軌**：在本機、rekordbox 資料夾或串流曲目上向左滑即可拆出人聲、旋律、貝斯、鼓組四軌並歸入 `Stems` 清單（對串流曲目拆分軌優先使用空閒播放機，不覆蓋已預備曲目）。可透過打擊墊或通道 EQ 旋鈕（`設定檔 → 播放 → 分軌 EQ 模式` 或 `Shift + Cue`）控制，支援本機頻譜分軌（基礎音質）或區域網路電腦執行 `htdemucs` 高音質分軌（`PRIME 4 G2` 與 `SYSTEM ONE` 在本機與串流曲目上皆使用官方 Stems Pro 並開啟 `分軌 EQ 模式`）。
- **7 大串流音源與 WebDAV/NAS**：來源選單內建 TIDAL、網易雲音樂、Spotify、Deezer、SoundCloud、Beatport 與 `Apple Music (EngineX)`（保留原廠 `Apple Music`），支援手機掃碼登入、FLAC / 320 kbps 音質切換（`設定 → 服務 → 串流音質`）、分平台快取、跨音源搜尋 `設定檔 → 曲庫 → OmniSource（在串流中顯示 USB/SD）` 與全機型歌單排序按鈕。`設定 → 服務 → 雲端` 管理多組 `WebDAV` 與 `NAS` 伺服器（各自獨立列於 `來源` 並跨 Engine Link 分享），`設定 → 裝置 → 從另一台裝置複製登入資訊` 可憑 `裝置代碼` 在播放機間複製登入與伺服器。
- **Rekordbox 隨身碟直讀與 Pro DJ Link**：直讀 rekordbox 5/6/7 隨身碟（`FAT32`、`exFAT`、`NTFS` 與 Mac `HFS+` 讀寫；不支援 `APFS`），插碟即顯示 `Device Library` 歌單並在播放期間於背景完成 `OneLibrary` 匯入，封面原位直讀不拷貝，支援 Hot Cue / Memory Cue / Loop 自動寫回、`曲目資訊` 編輯 `Genre` / `Label` / `Comment`、`三個資料夾` 各資料夾頂端顯示 `Stems` 列，以及 `設定檔 → 曲庫 → rekordbox 曲庫檢視`（`三個資料夾` / `合併曲庫` / `Device Library` / `OneLibrary`）。`設定 → 服務 → Pro DJ Link` 支援與 CDJ、XDJ-AZ 及電腦 rekordbox 7（`Export` 開 `LINK`）互聯、依需求載入拍線與 Cue、分享 USB/SD、交接 `MASTER` 並在影子軌或一體機 `線路輸入` 通道顯示波形。
- **聯機視圖、波形與四語介面**：`版面 → ENGINEX 視圖預設 → 顯示聯機碟機`（`關 / 開`）切換獨立播放機的聯機視圖：開啟後原廠 `版面 → 演出配置 → 播放機`（`2 軌` / `4 軌`）與 `波形`（`2 條波形` / `4 條波形`）各自獨立（`2 軌 + 2 條波形` 為雙播放機配對，`4 軌 + 2 條波形` 顯示四條曲目標題與兩條大波形，`4 軌 + 4 條波形` 顯示四條波形，所有雙軌波形版面下兩台皆將第 1 軌置於上方），`碟軌角色` 於 `2 軌` 下提供 `自動 / 1 / 2`、於 `4 軌` 下提供全部 7 項，`顯示聯機碟機` 下方提示會標明本機所用碟軌，兩台選用同一軌時雙方皆會發出警告（配 `顯示一體機` / `共享碟軌`；4 軌一體機使用 `聯機視圖` `原廠 / 線路輸入`）。提供 `視圖 1`–`視圖 5`、`介面縮放`、`熱標拍數倒數`、`雙欄瀏覽`（顯示 `曲風`，或目前排序的 `年份`/`新增日期`/`備註`）、`節拍跳躍打擊墊`（獨立播放機 `Shift + LOOP`，預設關閉）、`Denon` / `RGB` / `3-Band` 波形（`設定檔 → 顯示 → 波形樣式`）與四語切換（`設定 → 裝置 → 語言`）。
- **音訊、拔碟保護與 Web 主控台**：內建 `設定檔 → 安全 → 儲存裝置拔除保護`（`強制退出` 或熱拔時繼續播完已快取的 150 MiB 內本機曲目）、`0dB 防破音軟限幅`、`自動增益`、`推桿回音`、`PRIME 4 G2` `反轉交叉推桿`（`設定 → 混音器`）、`PRIME 4` `(PX)` 效果、通道 `FILTER` `先鋒風格效果 (Color FX)`、雙擊效果 `Frequency` 歸零 `All Bands`、`SC LIVE 2/4` 螢幕效果路由目標徽章、`先鋒效果延遲模式 (PX)`、`智慧同步`、21 項 DSP 保護、1 Gbps 網口與 `:8080` 主控台（Wi-Fi 傳歌、遺失重新定位、Icecast WAV / Shoutcast AAC `直播推流`、`音訊欠載（xrun）` 與含 `minimal-club-mode` 的 Mod 中心）。

DMX Studio 的選用 MaestroDMX 整合透過 OSC 跟隨已加上標記的曲目。音訊、乙太網路、DMX 和選用的 Xone:96 MIDI 接線請參閱 [MaestroDMX 設定指南](docs/mods/src/dmx-studio/README.md#maestrodmx-setup)。

---

## 5.4.0.1 更新內容（基於官方 Engine OS 5.4.0）

- **官方 Engine OS 5.4.0 底座**：全系 16 款機型升級至官方 Engine OS `5.4.0`（`5.4.0`、`5.4.0-sclive4`、`5.4.0-az04`），安裝器要求原廠 `5.4.0+`，徹底清理不再維護的 `5.0.4` 與 `5.3.0` 舊相容程式碼。
- **採納官方高頻修復，移除 `#172` 高頻補償**：官方 5.4.0 原生切換至 32-tap Kaiser Sinc `FFmpegResampler`，直接消除舊版 `48 → 96 kHz` Catmull-Rom 高頻滾降；移除 EngineX 的 `#172` Hi-Fi Output 補償開關與 DSP（舊 `settings.conf` 中的 `hifi_output=1` 會被靜默忽略，升級零報錯）。
- **記憶體與即時音訊路徑精簡**：移除僅 5.0.4 使用的主匯流排 Echo Out、主匯流排 Pioneer FX 死程式碼與 `#172` 補償鏈路，32 位元（armhf）鉤子的 `mlockall` 常駐 BSS 自 **`56.8 MiB` 降至 `41.5 MiB`**（淨省約 `15.3 MiB` 實體記憶體），同時完整保留每通道 Color FX（Sweep FX / `FILTER` 旋鈕）、PRIME 4 Beat FX 選型與原生 Transition FX。
- **rekordbox 隨需模式拍線/Cue 偏移重填與 M4A 編輯清單修復（#318）**：在 `5.3.0.5` r1 或 r2 下以隨需模式使用過的 rekordbox 隨身碟，升級後仍會保留舊的拍線、Cue 與 Loop 偏移（LAME CBR MP3、Lavc VBR MP3 與 FFmpeg M4A 約提前 23–26 ms），因為已載入過一次的項目不會被重新填充。在 `5.4.0.1` 中首次插入這類隨身碟時，EngineX 會重設所有按舊規則填充的曲目，並在下次載入時以修正後的偏移重填；於播放機本機分析過的曲目，以及 DJ 在播放機上修改過拍線、Cue 或 Loop 的曲目皆原樣保留。以空編輯項開頭的 M4A 編輯清單現在也能取得正確的編碼器延遲偏移（此前約偏差 23 ms），iTunes 檔案仍優先使用 `iTunSMPB`。
- **XDJ-AZ + 雙 SC6000 Pro DJ Link / 影子波形修復**：修復連接 XDJ-AZ 共享隨身碟時的影子波形恢復顯示與相容性辨識問題。
- **串流 Stems 不再佔用播放機**：對串流曲目點 Stems 不再需要空播放機，不會提示退出已載入的播放機，不會假裝把曲目載入播放機，也不會重新整理瀏覽清單。曲目可以立即載入播放，分軌渲染完成後才切換到 Stems 版本。
- **多服務離線曲庫瀏覽與免重算即時波形**：斷網開啟 **離線曲庫（Offline Library）** 即可直接瀏覽並載入 Spotify、Deezer、網易雲音樂、Apple Music (EngineX)、SoundCloud 與 Beatport 的本機快取曲目（支援一鍵切換原廠 `TIDAL（原生離線）`，並修復原廠 TIDAL 列誤顯示其他平台圖示）。快取檔案就地寫入真實曲名/歌手/專輯標籤（不再顯示數字或 Spotify 編碼），載入時直接複用既有波形與拍線，無需重新分析。
- **Engine 5.4.0 資料庫 Schema `3.0.3`、首次載入轉盤封面與一代機 PHONO 唱機輸出修復**：完整相容 Engine 5.4.0 的 `3.0.3` 資料庫格式（同時相容 `3.0.2`）；串流載入前同步暫存封面，修復轉盤螢幕首次載入不顯示封面的問題；一代獨立播放機 PHONO 唱機輸出改為依板卡 ALSA ID（如 SC5000 的 `hw:2` `JP07`）動態繫結內建 DAC，避免被 USB 轉盤螢幕與控制器佔號而失效。
- **隨身碟與 Pro DJ Link 穩定性修復（#372–#378、#381）**：隨身碟辨識更快，一支卡住的隨身碟不再拖住其他隨身碟或 SD 卡的掛載（#372、#373）；播放機延遲註冊時 Deck 2 播放保持穩定（#374）；讀不到 Engine 啟動時間時也會保留剛快取的串流曲目（#375）；透過 Pro DJ Link 瀏覽超過 4 萬首的 rekordbox 曲庫不再遺失第一頁，略過的曲目不再導致分析錯位或當機，分析快取限制大小並預留剩餘空間（#376–#378）；設定中的 `Show Stems List` 重新開機後保留，重新匯出既有的 rekordbox 隨身碟（含隨需模式）會同步更新後的 Cue 點，同時保留在播放機上分析過的曲目與在播放機上做的修改（#381）。
- **打擊墊、Beat Jump、Cue 顯示與 Mixstream Pro 全面升級（#381）**：
  - **Hot Cue 模式直觸 Hot Cue Loop**：在 Hot Cue 打擊墊模式下直接觸發與管理 Hot Cue Loop（啟用時打擊墊 LED 隨拍閃爍，Shift+打擊墊同步刪除），普通 Hot Cue 與無關 Memory Loop 維持原廠行為。
  - **Cue 編號與 Mixstream Pro 波形擴容**：收緊 Mixstream Pro 打擊墊列上下留白以放大捲動波形；無自訂備註時顯示 `Cue N` / `Loop N` 並在 Hot Cue Loop 墊上顯示循環圖示；概覽波形 Cue 標記下方新增精簡 `1`–`8` 數字編號徽章。
  - **Beat Jump 彈出調整與 Mixstream 碟軌快捷位**：點擊 Beat Jump 數值彈出 5 秒自動關閉的 `×1/2` / `×2` 浮層；Mixstream Pro 在碟軌列新增可設定快捷位（預設 `SLIP` 開關，可切換為內嵌 `Beat Jump ×1/2 ×2` 或關閉）。
  - **Mixstream Pro 解鎖全部 26 種 Beat FX 與左下角選效彈窗**：為 Mixstream Pro / Pro+ / Pro Go 解鎖全部 26 種 Engine Beat FX，點擊左下角 `EFFECT` 即可呼出完整效果清單與 4 槽位列，一鍵指派到 4 個實體 FX 按鍵。
  - **Roll 隱藏三連音與自訂 Pad Mode 按鍵 1–4**：新增 `隱藏 Roll 三連音 (1/4T, 1/2T)` 開關（重開機後切換為純 `1/32`–`4` 拍直拍），並支援在播放機設定與 Web 控制台自訂 4 個打擊墊模式鍵（預設 / Hot Cue / Saved Loop / Auto Loop / Roll / Slicer / Slicer Loop / Sampler / Stems / Beat Jump）。
- **Wi-Fi 與網路調校**：最佳化系統網路堆疊與 Wi-Fi 參數，改善線上串流與遠端同步傳輸表現。
- **Stems 純開源加速（Plan A）**：升級開源分軌管線與 `aac2` 編碼支援（純開源實作，絕不捆綁、擷取、散佈或寫死下載專有 inMusic / zplane `stems-processor` 二進位檔或模型權重）。
- **發佈產物精簡與二代 5.4.0 BuildID 安全校驗（#215）**：徹底退役 legacy `*-Data-Bundle.tar.gz`，精簡為 20 個乾淨發佈工件（16 個 `*-Update.img` + 4 個 `EngineX-Installer`）；二代機開機啟用新增 5.4.0 BuildID 安全校驗。

---

<a id="gallery"></a>

## 實機畫面

<table>
<tr>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-TW/12-4deck-shadow.png" width="100%" alt="四軌聯機與影子波形"><br>
<b>四軌聯機視圖與影子波形</b><br>
<sub>本機雙層音軌配合另一台播放機的即時影子軌</sub>
</td>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-TW/22-paired-player.png" width="100%" alt="雙碟機配對 2 軌視圖"><br>
<b>雙碟機配對 2 軌視圖（SC5000 / SC6000）</b><br>
<sub>本機目前 Layer 在上，配對碟機目前 Layer 在下</sub>
</td>
</tr>
<tr>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-TW/01-deck-stems-official-pads.png" width="100%" alt="4 軌 Stems 播放"><br>
<b>4 軌 Stems 分軌與 3-Band 波形</b><br>
<sub>主畫面顯示 Vocal、Melody、Bass、Drums 分軌控制</sub>
</td>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-TW/02-library-native-stems-list.png" width="100%" alt="曲庫 Stems 清單"><br>
<b>曲庫側邊欄 Stems 清單</b><br>
<sub>已分軌曲目歸入側邊欄歌單</sub>
</td>
</tr>
<tr>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-TW/03-sources-5-streaming-platforms.png" width="100%" alt="7 大串流音源"><br>
<b>來源選單內建 7 大串流</b><br>
<sub>TIDAL · 網易雲 · Spotify · Deezer · SoundCloud · Beatport · Apple Music (EngineX)</sub>
</td>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-TW/04-streaming-qr-login.png" width="100%" alt="手機掃碼登入"><br>
<b>手機 QR Code 登入</b><br>
<sub>手機掃碼登入帳號並同步歌單</sub>
</td>
</tr>
<tr>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-TW/08-control-center.png" width="100%" alt="控制中心"><br>
<b>下拉控制中心</b><br>
<sub>量化、智慧刷碟、波形樣式與智慧同步開關</sub>
</td>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-TW/11-layout-manager.png" width="100%" alt="版面頁視圖 1–5"><br>
<b>版面頁（視圖 1–5 與 EngineX 視圖預設）</b><br>
<sub>視圖 1–5、熱標拍數倒數、介面縮放、雙欄瀏覽、節拍跳躍打擊墊、顯示聯機碟機與共享碟軌</sub>
</td>
</tr>
<tr>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-TW/05-streaming-playlists-bpm-swipe.png" width="100%" alt="串流歌單 BPM 與調性"><br>
<b>BPM 與調性預覽 + 左滑拆 Stems</b><br>
<sub>載入前查看 BPM 與調性，向左滑拆分軌</sub>
</td>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-TW/06b-preferences-device.png" width="100%" alt="裝置設定"><br>
<b>裝置設定選單</b><br>
<sub>語言、打擊墊亮度、電源、複製設定、複製登入資訊與高速 SD 卡模式</sub>
</td>
</tr>
<tr>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-TW/06-preferences-enginex-github-update.png" width="100%" alt="螢幕線上升級"><br>
<b>設定 → 關於 / 更新：螢幕線上升級</b><br>
<sub>點擊螢幕「更新」按鈕下載並安裝新版本</sub>
</td>
<td width="50%" align="center" valign="top">
<img src="./docs/assets/screenshots/zh-TW/07-bluetooth-audio.png" width="100%" alt="藍牙音訊輸入與輸出"><br>
<b>藍牙音訊輸入與輸出</b><br>
<sub>連接手機播放或將播放機聲音輸出至藍牙喇叭</sub>
</td>
</tr>
</table>

---

<a id="benchmarks"></a>

## 效能與佔用對比（SC5000 實測）

| 對比項 | 官方原廠 / 舊版 | `EngineX OS 5.4.0.1`（SC5000 實測） | 實際效果 |
| :--- | :--- | :--- | :--- |
| **刷機後內建儲存佔用** | 舊版殘留約 `243 MB` | **核心與介面 `17.2 MB`**（含檔案系統驅動共 `45.6 MB`） | 騰出約 `200 MB` 內建儲存 |
| **閒置可用記憶體（總 `2 GB`）** | `~680 – 780 MB` | **`1,042 MB` 可用**（背景服務合計 `29.2 MB`） | 多留出 `~260 MB` 可用記憶體 |
| **Rekordbox 隨身碟讀取耗時** | 首次約 `8 分鐘`，重插 `15–24 秒` | **首次插碟 `< 2 秒`**，再次插碟 **`0.03 秒`** | 插入 Rekordbox 隨身碟即可播放 |
| **Hook 常駐記憶體（`mlockall` BSS）** | `56.8 MiB`（舊版 EngineX armhf） | **`41.5 MiB`**（armhf） | 淨省約 `15.3 MiB` 實體記憶體；採納官方 5.4.0 32-tap Kaiser Sinc 重取樣 |
| **有線網路孔速度** | 限制在 `100 Mbps` | **`1 Gbps`** 全雙工（Wi-Fi 約 `9–10 MB/s`） | 有線網路傳歌更快 |

---

<a id="install"></a>

## 如何安裝與升級

### 1. 命令列安裝器 `EngineX-Installer`（全系 16 款——原廠二代機首次必用一次）

- [Windows 10/11 x64](https://github.com/Cd1s/EngineX-OS/releases/latest/download/EngineX-Installer-5.4.0.1-windows-amd64.zip)
- [macOS Apple Silicon](https://github.com/Cd1s/EngineX-OS/releases/latest/download/EngineX-Installer-5.4.0.1-macos-arm64.zip)
- [macOS Intel](https://github.com/Cd1s/EngineX-OS/releases/latest/download/EngineX-Installer-5.4.0.1-macos-amd64.zip)
- [Linux x86_64](https://github.com/Cd1s/EngineX-OS/releases/latest/download/EngineX-Installer-5.4.0.1-linux-amd64.tar.gz)

解壓後於終端機執行 `Install-EngineX.bat`（Windows）、`Install-EngineX.command`（macOS）或 `./install-enginex.sh`（Linux）。安裝器自動探索區域網路內或處於 USB 韌體更新模式的播放機，校驗 `SHA256SUMS.txt.sig` 簽章並原生刷入 `*-Update.img`，無需安裝 Python、fastboot、libusb 或 WSL（Windows 按提示自動綁定微軟簽章 WinUSB 驅動；Linux USB 存取可能需要 `sudo`）。
**注意**：原廠二代機請先用 Engine DJ 官方更新工具升級至官方 Engine OS 5.4.0 或更新版本（在 `設定 → 關於 / 更新` 查看版本號：安裝器要求原廠 `5.4.0+` 並於舊原廠系統上直接停止，二代機開機啟動亦會執行 5.4.0 BuildID 安全校驗），拔下隨身碟與 SD 卡，並在播放機正常執行時備份資料——二代機首次透過 USB 解鎖會清空內建儲存（若已開啟 root SSH，走區域網路安裝會保留）。`PRIME 4 G2` 與 `SYSTEM ONE` 在 USB 寫入完成後需按電源鍵關機再開機。刷寫過程中切勿斷電或拔線。

### 2. 一代機——隨身碟直接刷入（`*-Update.img`）

下載對應機型的 `*-Update.img`，不改名複製到 FAT32 或 exFAT 隨身碟根目錄，插入播放機後開啟 **設定 → 關於 / 更新 → 韌體更新模式 → 選項 → USB/SD**：

- **Denon DJ SC5000 Prime**：[`SC5000-5.4.0.1-EngineX-OS-Denon-SC5000-Prime-JP07-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/SC5000-5.4.0.1-EngineX-OS-Denon-SC5000-Prime-JP07-Update.img)
- **Denon DJ SC5000M Prime**：[`SC5000M-5.4.0.1-EngineX-OS-Denon-SC5000M-Prime-JP08-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/SC5000M-5.4.0.1-EngineX-OS-Denon-SC5000M-Prime-JP08-Update.img)
- **Denon DJ SC6000 Prime**：[`SC6000-5.4.0.1-EngineX-OS-Denon-SC6000-Prime-JP13-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/SC6000-5.4.0.1-EngineX-OS-Denon-SC6000-Prime-JP13-Update.img)
- **Denon DJ SC6000M Prime**：[`SC6000M-5.4.0.1-EngineX-OS-Denon-SC6000M-Prime-JP14-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/SC6000M-5.4.0.1-EngineX-OS-Denon-SC6000M-Prime-JP14-Update.img)
- **Denon DJ PRIME 4**：[`PRIME4-5.4.0.1-EngineX-OS-Denon-PRIME-4-JC11-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/PRIME4-5.4.0.1-EngineX-OS-Denon-PRIME-4-JC11-Update.img)
- **Denon DJ PRIME 2**：[`PRIME2-5.4.0.1-EngineX-OS-Denon-PRIME-2-JC16-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/PRIME2-5.4.0.1-EngineX-OS-Denon-PRIME-2-JC16-Update.img)
- **Denon DJ PRIME GO**：[`PRIMEGO-5.4.0.1-EngineX-OS-Denon-PRIME-GO-JP11-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/PRIMEGO-5.4.0.1-EngineX-OS-Denon-PRIME-GO-JP11-Update.img)
- **Numark Mixstream Pro**：[`MIXSTREAMPRO-5.4.0.1-EngineX-OS-Numark-Mixstream-Pro-NH08-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/MIXSTREAMPRO-5.4.0.1-EngineX-OS-Numark-Mixstream-Pro-NH08-Update.img)

### 3. 二代機——統一 `*-Update.img` 與螢幕線上升級（OTA）

二代機先升級至官方 Engine OS `5.4.0+` 並用 `EngineX-Installer` 解鎖一次後（或已在已解鎖的 EngineX 上執行），即可將下方 `*-Update.img` 放入 FAT32/exFAT 隨身碟升級，或在連網後點 **設定 → 關於 / 更新 → 更新** 線上升級（`5.4.0.1` 已徹底退役 legacy `*-Data-Bundle.tar.gz`，#215；Release 精簡為 20 個統一工件：`16` 個 `*-Update.img` + `4` 個 `EngineX-Installer`）：

- **Denon DJ SC LIVE 4**：[`SCLIVE4-5.4.0.1-EngineX-OS-Denon-SC-LIVE-4-JP21-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/SCLIVE4-5.4.0.1-EngineX-OS-Denon-SC-LIVE-4-JP21-Update.img)
- **Denon DJ SC LIVE 2**：[`SCLIVE2-5.4.0.1-EngineX-OS-Denon-SC-LIVE-2-JP20-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/SCLIVE2-5.4.0.1-EngineX-OS-Denon-SC-LIVE-2-JP20-Update.img)
- **Denon DJ PRIME 4+**：[`PRIME4PLUS-5.4.0.1-EngineX-OS-Denon-PRIME-4-Plus-JC11S-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/PRIME4PLUS-5.4.0.1-EngineX-OS-Denon-PRIME-4-Plus-JC11S-Update.img)
- **Denon DJ PRIME GO+**：[`PRIMEGOPLUS-5.4.0.1-EngineX-OS-Denon-PRIME-GO-Plus-JP11S-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/PRIMEGOPLUS-5.4.0.1-EngineX-OS-Denon-PRIME-GO-Plus-JP11S-Update.img)
- **Numark Mixstream Pro+**：[`MIXSTREAMPROPLUS-5.4.0.1-EngineX-OS-Numark-Mixstream-Pro-Plus-NH08S-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/MIXSTREAMPROPLUS-5.4.0.1-EngineX-OS-Numark-Mixstream-Pro-Plus-NH08S-Update.img)
- **Numark Mixstream Pro Go**：[`MIXSTREAMPROGO-5.4.0.1-EngineX-OS-Numark-Mixstream-Pro-Go-NH10-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/MIXSTREAMPROGO-5.4.0.1-EngineX-OS-Numark-Mixstream-Pro-Go-NH10-Update.img)
- **Denon DJ PRIME 4 G2**：[`PRIME4G2-5.4.0.1-EngineX-OS-Denon-PRIME-4-G2-JP24-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/PRIME4G2-5.4.0.1-EngineX-OS-Denon-PRIME-4-G2-JP24-Update.img)
- **Rane SYSTEM ONE**：[`SYSTEMONE-5.4.0.1-EngineX-OS-Rane-SYSTEM-ONE-RMZ2-Update.img`](https://github.com/Cd1s/EngineX-OS/releases/latest/download/SYSTEMONE-5.4.0.1-EngineX-OS-Rane-SYSTEM-ONE-RMZ2-Update.img)

### 4. 恢復官方韌體與選配電腦端服務

- **恢復官方 Engine OS 5.4.0**：先讓播放機啟動一次 `5.4.0.1` 並連入與電腦相同的區域網路，執行 `Restore-Official-Firmware.bat` / `.command` / `.sh`（`enginex-installer --restore-stock`）。第一代機型先確認清理快取，拔除含更新檔案的儲存裝置，進入電腦更新模式（SC5000/SC6000 按住 `MEDIA EJECT + SOURCE + LAYER` 開機；其他第一代機型依[官方更新說明](https://support.enginedj.com/support/solutions/articles/69000797882)操作），保持供電與 USB 連線直到官方 `5.4.0` 刷入完成；若第一代機型已停在原廠 Logo，請先刷入 EngineX 啟動一次再恢復。第二代機型可在 `:8080` 主控台點 `解除安裝恢復原廠` 或區域網路執行 `enginex-installer --uninstall`（保留曲庫與設定）。
- **電腦端 Stems 與自建後端（兩種模式）**：
  - **模式 A — 一體式伺服器**：在 `Debian 12`、`Debian 13` 或 `Ubuntu 24.04`（`amd64`/`arm64`，`systemd`）原始碼目錄執行 `sudo bash deploy/one-click-backend.sh`（預設 `--stems auto`：備有 NVIDIA GPU 或至少 `8 GB` 記憶體時自動選用 `htdemucs`，較小的主機退回 `hpss`，r2 播放機會略過僅 `hpss` 的後端並改用區域網路電腦或本機分軌，#238；加 `--stems demucs` 可強制啟用 `htdemucs`），同一台主機同時執行登入中繼、選配 Apple Music 輔助服務與 Stems 渲染器；只要播放機能連上中繼位址，外出演出也能使用。以 `enginex-installer --setup-backend` 或 `:8080` 綁定一次即可（預設開啟 Quick Tunnel，或加 `--public https://relay.example.com` 接既有 HTTPS 反向代理）。
  - **模式 B — 拆分部署（輕量中繼 + 家用電腦 Stems）**：小主機只跑登入中繼與選配 Apple Music 輔助服務：`sudo bash deploy/one-click-backend.sh --stems none`（此模式下中繼主控台的 Stems 卡片顯示 `離線 / 未連線` 屬正常設計；之後不帶 `--stems none` 重跑一鍵腳本即可恢復伺服器 Stems，無需重下模型或重設權杖）；同時於同區域網路電腦（預裝 Python 3）解壓安裝器並執行 `stems/run-home-worker.command`（macOS 雙擊）、`./stems/run-home-worker.sh`（macOS/Linux）或 `powershell -ExecutionPolicy Bypass -File .\stems\run-home-worker.ps1`（Windows），打碟期間保持視窗開啟，播放機免填 IP 與密碼自動探索（僅服務同區域網路播放機）。
  - **播放機 Stems 選擇與退回順序**：每首曲目依「① 已設定的 `htdemucs` 後端（僅 `hpss`、忙碌中、`--stems none` 或 5 秒逾時則跳過）→ ② 同區域網路自動探索的 `htdemucs` 電腦服務 → ③ 本機基礎分軌」依序嘗試（遠端中途斷線/卡住會由本機接手完成，#197；狀態見 `設定檔 → 曲庫` 與 `設定 → 關於 / 更新`）。
  - **4G/5G 掃碼與詳情**：手機以 4G/5G 掃碼登入時，可在 `http://<deck-ip>:8080` 開啟 `Cloudflare Quick Tunnel`（`設定 → 裝置 → 遠端存取`）或搭配上述自建後端；詳見 [`deploy/relay-host/README.md`](./deploy/relay-host/README.md)、[線上使用文件](https://enginexdj.com)與 [`CONTRIBUTING.md`](./CONTRIBUTING.md)。

---

<a id="sponsor"></a>

## 讚賞與支持

<table>
<tr>
<td width="33%" align="center" valign="top">
<img src="./docs/assets/sponsor-wechat.jpg" height="260" alt="微信讚賞碼"><br>
<b>微信讚賞碼</b><br>
<sub>微信掃碼讚賞</sub>
</td>
<td width="33%" align="center" valign="top">
<img src="./docs/assets/sponsor-binance-pay.jpg" height="260" alt="Binance Pay 收款碼"><br>
<b>幣安支付 (Binance Pay)</b><br>
<sub>幣安 ID：<code>565380652</code>（0 手續費）</sub>
</td>
<td width="33%" align="center" valign="top">
<img src="./docs/assets/sponsor-evm-usdt.jpg" height="260" alt="USDT EVM 收款碼"><br>
<b>USDT / USDC（EVM 鏈）</b><br>
<sub><code>0x35e0c53dd887b37cd5db0064291f7c5a7442bc91</code></sub>
</td>
</tr>
</table>

<div align="center">
<sub>MIT License · EngineX OS 是獨立的開源專案，與 inMusic Brands、Denon DJ、Numark 或 Rane 無關。本儲存庫不散佈任何受版權保護的原廠韌體二進位檔案。</sub>
</div>
