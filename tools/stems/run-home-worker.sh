#!/bin/sh
# Turn this computer (macOS or Linux; Windows: WSL with mirrored networking)
# into the Stems renderer (and optional domain-free Cloudflare Quick Tunnel relay)
# for EngineX OS decks. Decks on the same LAN find it automatically (UDP 17891),
# and --with-tunnel starts a zero-config https://*.trycloudflare.com public relay.
#
#   tools/stems/run-home-worker.sh                        # default: install demucs (htdemucs) and use it
#   tools/stems/run-home-worker.sh hpss                   # fast spectral split, numpy + scipy only
#   tools/stems/run-home-worker.sh --with-tunnel [hpss]   # also launch domain-free Cloudflare Quick Tunnel
#
# Needs python3 and the enginex-stemsd binary (in PATH, next to this script, or
# ENGINEX_STEMSD=/path).
# Python packages go into ~/.enginex-stems/venv.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
home_dir=${ENGINEX_STEMS_HOME:-$HOME/.enginex-stems}
venv=$home_dir/venv
with_tunnel=${ENGINEX_WITH_TUNNEL:-0}
backend=""

for arg in "$@"; do
  case "$arg" in
    --with-tunnel|--tunnel)
      with_tunnel=1
      ;;
    *)
      backend="$arg"
      ;;
  esac
done
backend=${backend:-${ENGINEX_STEMS_BACKEND:-demucs}}

bin=${ENGINEX_STEMSD:-$(command -v enginex-stemsd || echo "$here/enginex-stemsd")}
if [ ! -x "$bin" ] && [ -x "$here/enginex-stemsd" ]; then
  bin="$here/enginex-stemsd"
fi
if [ ! -x "$bin" ]; then
  echo "EngineX OS: enginex-stemsd not found: put the release binary next to this script or build it with 'go build ./cmd/enginex-stemsd'" >&2
  exit 1
fi
[ -x "$venv/bin/python3" ] || python3 -m venv "$venv"
py=$venv/bin/python3
"$py" -c 'import numpy, scipy' 2>/dev/null || "$py" -m pip install -q numpy scipy
# #197: PyAV lets this computer also encode the stems for the deck; without it the deck encodes them as before.
"$py" -c 'import av' 2>/dev/null || "$py" -m pip install -q av || echo "EngineX OS: PyAV unavailable; the deck encodes the stems itself" >&2
is_apple_silicon=0
if [ "$(uname -s)" = Darwin ] && [ "$(uname -m)" = arm64 ]; then
  is_apple_silicon=1
fi
case $backend in
  demucs|htdemucs)
    if [ "$is_apple_silicon" = 1 ] && [ "${STEMS_DEMUCS_ENGINE:-auto}" != torch ]; then
      "$py" -c 'import demucs_mlx, mlx' 2>/dev/null || "$py" -m pip install -q demucs-mlx || \
        { "$py" -c 'import demucs' 2>/dev/null || "$py" -m pip install -q demucs; }
    else
      "$py" -c 'import demucs' 2>/dev/null || "$py" -m pip install -q demucs
    fi
    ;;
  auto)
    if [ "$is_apple_silicon" = 1 ] && [ "${STEMS_DEMUCS_ENGINE:-auto}" != torch ]; then
      "$py" -c 'import demucs_mlx, mlx' 2>/dev/null || "$py" -m pip install -q demucs-mlx || \
        "$py" -c 'import demucs' 2>/dev/null || "$py" -m pip install -q demucs || \
        echo "EngineX OS: demucs unavailable for auto backend; falling back to hpss" >&2
    else
      "$py" -c 'import demucs' 2>/dev/null || "$py" -m pip install -q demucs || echo "EngineX OS: demucs unavailable for auto backend; falling back to hpss" >&2
    fi
    ;;
esac
if [ "$("$py" "$here/worker.py" --backend "$backend" --print-backend)" = htdemucs ]; then
  # Fetch the model weights now, not during a deck's first session.
  if [ "$is_apple_silicon" = 1 ] && [ "${STEMS_DEMUCS_ENGINE:-auto}" != torch ] && "$py" -c 'import demucs_mlx, mlx' 2>/dev/null; then
    "$py" -c 'from demucs_mlx.api import Separator; Separator(model="htdemucs")'
  else
    "$py" -c 'from demucs.pretrained import get_model; get_model("htdemucs")'
  fi
  # An NVIDIA GPU that PyTorch cannot use means rendering on the CPU: say so.
  if command -v nvidia-smi >/dev/null 2>&1; then
    cuda=$("$py" "$here/worker.py" --cuda-check) || cuda="the CUDA check failed"
    if [ "$cuda" != ok ]; then
      index=$("$py" "$here/worker.py" --torch-index "$(nvidia-smi --query-gpu=compute_cap --format=csv,noheader 2>/dev/null)" | cut -d' ' -f1)
      echo "EngineX OS: WARNING: this computer has an NVIDIA GPU, but PyTorch cannot use it: $cuda" >&2
      echo "EngineX OS: Stems will not use the GPU: they render on the CPU, many times slower, or fail. Fix: $py -m pip install --force-reinstall torch torchaudio --index-url https://download.pytorch.org/whl/$index" >&2
    fi
  fi
fi

relay_bin=${ENGINEX_RELAY:-$(command -v enginex-relay || true)}
if [ -z "$relay_bin" ]; then
  if [ -x "$here/enginex-relay" ]; then
    relay_bin="$here/enginex-relay"
  fi
fi

token_file=""
if [ "$with_tunnel" = "1" ]; then
  mkdir -p "$home_dir"
  token_file="$home_dir/stems-token"
  if [ ! -s "$token_file" ]; then
    (umask 077 && "$py" -c 'import secrets; print(secrets.token_hex(16))' > "$token_file")
  fi
  chmod 600 "$token_file"
  if [ -n "$relay_bin" ] && [ -x "$relay_bin" ]; then
    echo "EngineX OS: starting enginex-relay with domain-free Cloudflare Quick Tunnel (-public auto)..." >&2
    "$relay_bin" -public auto -stems-target http://127.0.0.1:17890 -stems-token-file "$token_file" -state "$home_dir/relay-state" &
    tunnel_pid=$!
    trap 'kill "$tunnel_pid" 2>/dev/null || true' EXIT INT TERM
  else
    cf_bin=$(command -v cloudflared || echo "$home_dir/bin/cloudflared")
    if [ ! -x "$cf_bin" ]; then
      mkdir -p "$home_dir/bin"
      arch=$(uname -m)
      case "$(uname -s):$arch" in
        Linux:aarch64|Linux:arm64) cf_asset="cloudflared-linux-arm64" ;;
        Linux:armv*)               cf_asset="cloudflared-linux-arm" ;;
        Linux:x86_64|Linux:amd64)  cf_asset="cloudflared-linux-amd64" ;;
        *)                         cf_asset="" ;;
      esac
      if [ -n "$cf_asset" ]; then
        echo "EngineX OS: downloading $cf_asset for domain-free Quick Tunnel..." >&2
        curl -fsSL "https://github.com/cloudflare/cloudflared/releases/latest/download/$cf_asset" -o "$home_dir/bin/cloudflared" && chmod 755 "$home_dir/bin/cloudflared"
        cf_bin="$home_dir/bin/cloudflared"
      fi
    fi
    if [ -x "$cf_bin" ]; then
      echo "EngineX OS: starting Cloudflare Quick Tunnel for enginex-stemsd (http://127.0.0.1:17890)..." >&2
      echo "EngineX OS: tunnel bearer token stored in $token_file (set this as your deck Relay Password; LAN decks stay zero-config)" >&2
      "$cf_bin" tunnel --no-autoupdate --url http://127.0.0.1:17890 &
      tunnel_pid=$!
      trap 'kill "$tunnel_pid" 2>/dev/null || true' EXIT INT TERM
    else
      echo "EngineX OS: install cloudflared or enginex-relay to use --with-tunnel on this platform" >&2
      exit 1
    fi
  fi
else
  echo "EngineX OS: LAN Stems worker starting (tip: pass --with-tunnel to also launch a domain-free Cloudflare Quick Tunnel)" >&2
fi

# One render at a time on a computer with 8 GB or less: two htdemucs sessions next to other work made an 8 GB Mac
# mini swap and stall a render (#197 round 3). ENGINEX_STEMS_SESSIONS overrides; unknown memory keeps two.
sessions=${ENGINEX_STEMS_SESSIONS:-}
if [ -z "$sessions" ]; then
  mem=$(sysctl -n hw.memsize 2>/dev/null || awk '/^MemTotal:/ {printf "%.0f", $2 * 1024}' /proc/meminfo 2>/dev/null || echo 0)
  sessions=2
  case $mem in ''|0|*[!0-9]*) ;; *) [ "$mem" -gt 9126805504 ] || sessions=1 ;; esac
fi
# A render starts only with this much memory free (enginex-stemsd's default: 2048 MB for htdemucs, 512 for hpss).
# ENGINEX_STEMS_MIN_FREE_MB raises it when the worker's `render:` line shows a larger peak on this computer.
min_free=
case ${ENGINEX_STEMS_MIN_FREE_MB:-} in
  '') ;;
  *[!0-9]*) echo "ENGINEX_STEMS_MIN_FREE_MB must be a whole number of MB" >&2; exit 2 ;;
  *) min_free="-min-free-mb $ENGINEX_STEMS_MIN_FREE_MB" ;;
esac
# shellcheck disable=SC2086 # min_free is a flag and its value, or nothing
exec "$bin" -listen 0.0.0.0:17890 -token-file "$token_file" -python "$py" -worker "$here/worker.py" -backend "$backend" -sessions "$sessions" $min_free
