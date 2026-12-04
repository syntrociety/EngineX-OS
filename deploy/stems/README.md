# Remote Stems renderer (`enginex-stemsd`)


Engine 5.0.4 runs its Stems separator as a child process. On SC5000 that child
is `stems-processor`, which forwards the child's byte stream unchanged to a
remote renderer; Engine still writes the encrypted `.stems` file itself.

```text
Engine ─stdin/stdout─ stems-processor ══HTTPS══ enginex-relay /v1/engine ── 127.0.0.1:6596 enginex-stemsd ── worker.py
          (deck)          console password          (public)      internal token        (loopback)
```

This is the all-in-one backend. In the split mode the server is installed with
`one-click-backend.sh --stems none` and has no renderer; a computer on the decks'
network runs `enginex-stemsd` from the installer's `stems/` folder
([`tools/stems/README.md`](../../tools/stems/README.md)) and the decks find it
themselves (see [Deck client settings](#deck-client-settings)).

The separator in [`tools/stems/worker.py`](../../tools/stems/worker.py) supports
both a fast causal spectral HPSS / centre-harmonic separator (`--backend hpss`,
default) and an optional HTDemucs 4-stem neural GPU/CPU separator
(`--backend demucs|auto`). In both modes the four stems sum back to the input.
Decks send tracks only to a renderer that offers HTDemucs: the deck's own
separator measured better than HPSS (#238).

## Code

| Path | Role |
|---|---|
| `internal/stems` | Wire protocol: client `Proxy`, renderer `Backend`, LAN mDNS/UDP discovery (`FindLAN`), on-deck `LocalRender` |
| `internal/stemsproc` | Deck client, run as `enginex-suite stems-processor` (`/usr/local/bin/stems-processor`) |
| `cmd/enginex-stemsd` | Renderer HTTP service with multi-session support and LAN mDNS/UDP responder |
| `cmd/enginex-relay` | Public entry point (`POST /v1/engine`, `GET /healthz/stems`) |
| `tools/stems` | `worker.py`, `run-home-worker.sh`, `run-home-worker.ps1`, `render.py`, `test_worker.py` |

## Deck client settings

`stems-processor` picks a renderer for each render, in this order
(`run` in `internal/stemsproc/stemsproc.go`):

1. The configured endpoint: `ENGINEX_STEMS_URL` if Engine's environment sets it
   (the image never does; `stems-probe` and tests do), else the relay in
   stream-sync's `/data/enginex/state/deemix-config.json`, the optional relay
   address (`relayUrl`, e.g. `https://relay.example.com`) and password
   (`deemixPassword`) the deck console manages. It gets the track only if its
   health check (`GET /healthz/stems` on a relay, `/healthz` on a renderer,
   5 s) reports HTDemucs and not busy.
2. A worker on the deck's network: the one recorded in
   `/data/enginex/state/stems-lan.json` if its `/healthz` still answers, else
   one that answers mDNS (`_enginex-stems._tcp.local.`) or the UDP broadcast
   probe (`17891`) within about 1.2 s, never the configured relay itself. It
   must report HTDemucs, be free and have a LAN address; it gets no password.
3. The deck's own separator, `LocalRender`, on CPU 3 at idle priority.

A renderer whose health check answers anything else (HPSS only, busy, an
error status such as the 502 of a relay installed with `--stems none`, or no
answer) is skipped, so a relay without Stems costs a deck one health request
per render and changes nothing else. A renderer that refuses the session while
only its replayable start was sent is skipped too; once the audio went to a
renderer, one that fails or stalls hands the rest of the render to the deck's
own separator (#197).

| Variable | Effect |
|---|---|
| `ENGINEX_STEMS_URL` | Talk to this renderer or relay directly instead |
| `ENGINEX_STEMS_TOKEN` | Credential to present (replaces the config password, or the token file in direct mode) |
| `ENGINEX_STEMS_TOKEN_FILE` | Direct-mode token file, default `/etc/enginex-stems/token` |
| `ENGINEX_STEMS_CONFIG` | Alternative relay settings file |

Addresses must be `https`, or `http` to a loopback, private or tailnet address.

## Build and test (on the build host, never on the Mac)

```sh
remote-build -- '. /etc/profile.d/buildtools.sh; go test -race ./internal/stems ./cmd/enginex-relay && (cd tools/stems && python3 -m unittest test_worker)'
remote-build -- '. /etc/profile.d/buildtools.sh; CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o out/enginex-stemsd ./cmd/enginex-stemsd'
remote-build -- '. /etc/profile.d/buildtools.sh; GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o out/enginex-suite ./cmd/enginex-suite'
```

`render.py in.wav outdir --client <stems-processor>` runs a real WAV through
any client and writes vocals/bass/drums/melody WAVs.

## Session end

The client sends `X-Stems-Framing: 1`; `enginex-stemsd` then wraps its reply in
`'D'` + uint32 length frames and closes with `'E'` + `ok|failed` only after the
worker exited cleanly. The relay passes the header through. The client exits 0
only on `E ok` with a session `internal/stems.Session` finds complete (done,
every frame returned, `returnFrames=0` last), so it no longer waits for an
HTTP trailer the deck's edge proxy never delivered (2026-11-03: a 120 s idle
timeout and exit 1 after every render). Old clients or backends fall back to
the trailer. A greeting-only run (`</dev/null`) still exits 0.

`stems-probe [-seconds N] [-block N] <client>` plays Engine against a client:
lockstep blocks, `done`, stdin left open, and reports per-block wait and how
long the child took to exit. See `docs/STEMS-REMOTE-ACCEPTANCE-20261103.md`.

## Deploy

1. Back up the deployed relay binary, unit, `/opt/enginex-stems`, the stemsd
   unit and `/etc/enginex-stems` to agent-backup first.
2. Renderer: use `install-backend.sh <staging-dir>` (reruns preserve the token). It generates `/etc/enginex-stems/token` (0600) and starts
   [`enginex-stemsd.service`](enginex-stemsd.service) on `127.0.0.1:6596`. The
   worker needs system `python3` with NumPy and SciPy.
3. Relay: install the new `enginex-relay` binary and the credential drop-in
   [`../relay-host/50-stems.conf`](../relay-host/50-stems.conf); restart it and check
   `GET /healthz/stems` with the console password from a program that reads it
   from a file (not on a command line).
4. Deck: install the new `stems-processor`. The old client posted straight to
   the renderer's LAN address with `/etc/enginex-stems/token`; that token file is
   no longer needed on the deck.

Upgrade order matters on a host still running the old LAN listener
(`192.168.6.104:6596`): either move the renderer to loopback before switching
the relay, or start the relay with `-stems-target http://192.168.6.104:6596`
until old deck clients are replaced.

## Rollback

Restore the previous relay binary/unit and remove the drop-in; restore the
previous stemsd unit (LAN listener) and the previous deck client plus its
token file from the backup. Keep user audio and databases untouched.

## Switching an existing host

Run from a current checkout on Debian 12, Debian 13, or Ubuntu 24.04 (amd64 or
arm64; all work out of the box) after backing up the existing state and renderer
token:

```sh
sudo bash deploy/one-click-backend.sh                  # --stems auto (default: HTDemucs on GPU or >= 8 GB RAM, else HPSS)
sudo bash deploy/one-click-backend.sh --stems demucs   # force HTDemucs, GPU or CPU
sudo bash deploy/one-click-backend.sh --stems hpss     # force / switch back to HPSS
sudo bash deploy/one-click-backend.sh --stems none     # split mode: no renderer here
```

`--stems none` runs split mode without Stems: it stops and disables
`enginex-stemsd` and removes the relay's `50-stems.conf` drop-in, while keeping
`/opt/enginex-stems`, the venv, the cache and `/etc/enginex-stems/token`, so
any other `--stems` value brings Stems back.

`--stems auto` (the default) selects HTDemucs automatically if `nvidia-smi -L`
lists an NVIDIA GPU or Linux reports at least 8 GB (8 GiB) of total RAM
(`MemTotal`); otherwise it falls back to HPSS (which decks skip in favor of a
LAN worker or their own separator, #238). `--stems demucs` forces HTDemucs.
Demucs uses a dedicated venv at `/opt/enginex-stems/venv`, official PyTorch
CUDA wheels for the detected GPU (then CPU wheels if they fail), and PyPI for
Demucs. If PyTorch or Demucs cannot be installed, `auto` reports the failure
and starts HPSS. The service caches the `htdemucs` weights under
`/var/lib/enginex-stems/cache` and fetches them at startup during install. The
installer reports the backend from `/healthz` and the result of the service's
CUDA check. CPU rendering is slower. Switching back to HPSS removes the
installer's drop-in and keeps the venv and cache for reuse.

The renderer installer preserves `/etc/enginex-stems/token` on rerun. See
[`deploy/relay-host`](../relay-host/README.md) for relay compatibility names and
backend setup on a flashed deck.
