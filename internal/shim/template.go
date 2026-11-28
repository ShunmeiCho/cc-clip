package shim

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

const xclipShimTemplate = `#!/bin/bash
# cc-clip xclip shim - intercepts Claude Code clipboard calls
# Installed by: cc-clip install
# Remove with:  cc-clip uninstall

set -euo pipefail

CC_CLIP_PORT="${CC_CLIP_PORT:-%d}"
CC_CLIP_ADDR="127.0.0.1:${CC_CLIP_PORT}"
CC_CLIP_TOKEN_FILE="${CC_CLIP_TOKEN_FILE:-${HOME}/.cache/cc-clip/session.token}"
CC_CLIP_SESSION_FILE="${CC_CLIP_SESSION_FILE:-${HOME}/.cache/cc-clip/session.id}"
CC_CLIP_PROBE_TIMEOUT_MS="${CC_CLIP_PROBE_TIMEOUT_MS:-500}"
CC_CLIP_FETCH_TIMEOUT_MS="${CC_CLIP_FETCH_TIMEOUT_MS:-5000}"
CC_CLIP_TOTAL_TIMEOUT_MS="${CC_CLIP_TOTAL_TIMEOUT_MS:-8000}"
REAL_XCLIP="%s"
_CC_CLIP_SELF_PATH="${BASH_SOURCE[0]:-$0}"
case "$_CC_CLIP_SELF_PATH" in
    */*) _CC_CLIP_SELF_DIR="${_CC_CLIP_SELF_PATH%%/*}" ;;
    *) _CC_CLIP_SELF_DIR="$(pwd)" ;;
esac
if ! _CC_CLIP_SELF_DIR="$(cd "$_CC_CLIP_SELF_DIR" 2>/dev/null && pwd)"; then
    _CC_CLIP_SELF_DIR="$(pwd)"
fi
_CC_CLIP_SELF_FILE="$_CC_CLIP_SELF_DIR/${_CC_CLIP_SELF_PATH##*/}"

_cc_clip_log() {
    if [ "${CC_CLIP_DEBUG:-}" = "1" ]; then
        echo "cc-clip-shim: $*" >&2
    fi
}

_cc_clip_resolve_real_xclip() {
    if [ -n "${REAL_XCLIP:-}" ] && [ -x "$REAL_XCLIP" ]; then
        local real_parent real_name real_dir real_path
        case "$REAL_XCLIP" in
            */*) real_parent="${REAL_XCLIP%%/*}"; real_name="${REAL_XCLIP##*/}" ;;
            *) real_parent="."; real_name="$REAL_XCLIP" ;;
        esac
        real_dir="$(cd "$real_parent" 2>/dev/null && pwd)" || real_dir=""
        real_path="$real_dir/$real_name"
        if [ "$real_path" != "$_CC_CLIP_SELF_FILE" ]; then
            printf '%%s\n' "$REAL_XCLIP"
            return 0
        fi
    fi

    local old_ifs="$IFS"
    IFS=:
    local dir
    for dir in $PATH; do
        [ -n "$dir" ] || dir="."
        local abs_dir
        abs_dir="$(cd "$dir" 2>/dev/null && pwd)" || continue
        [ "$abs_dir" = "$_CC_CLIP_SELF_DIR" ] && continue
        if [ -x "$abs_dir/xclip" ] && [ ! -d "$abs_dir/xclip" ]; then
            IFS="$old_ifs"
            printf '%%s\n' "$abs_dir/xclip"
            return 0
        fi
    done
    IFS="$old_ifs"
    return 1
}

_cc_clip_fallback() {
    local real_xclip
    if ! real_xclip="$(_cc_clip_resolve_real_xclip)"; then
        echo "cc-clip-shim: real xclip binary not found; install xclip or remove the cc-clip shim" >&2
        exit 127
    fi
    _cc_clip_log "falling back to real xclip: $real_xclip $*"
    exec "$real_xclip" "$@"
}

_cc_clip_read_token() {
    if [ ! -f "$CC_CLIP_TOKEN_FILE" ]; then
        return 1
    fi
    cat "$CC_CLIP_TOKEN_FILE"
}

_cc_clip_session_header() {
    if [ -f "$CC_CLIP_SESSION_FILE" ]; then
        echo "X-CC-Clip-Session: $(cat "$CC_CLIP_SESSION_FILE" 2>/dev/null)"
    fi
}

_cc_clip_curl_config() {
    local token="$1"
    local session_hdr="${2:-}"
    printf 'header = "Authorization: Bearer %%s"\n' "$token"
    printf 'header = "User-Agent: cc-clip/0.1"\n'
    if [ -n "$session_hdr" ]; then
        printf 'header = "%%s"\n' "$session_hdr"
    fi
}

_cc_clip_probe() {
    local timeout_s
    timeout_s=$(awk "BEGIN {printf \"%%f\", ${CC_CLIP_PROBE_TIMEOUT_MS}/1000}")
    if command -v timeout >/dev/null 2>&1; then
        timeout "$timeout_s" bash -c "echo >/dev/tcp/${CC_CLIP_ADDR%%%%:*}/${CC_CLIP_ADDR##*:}" 2>/dev/null
    elif command -v nc >/dev/null 2>&1; then
        nc -z -w 1 "${CC_CLIP_ADDR%%%%:*}" "${CC_CLIP_ADDR##*:}" 2>/dev/null
    else
        bash -c "echo >/dev/tcp/${CC_CLIP_ADDR%%%%:*}/${CC_CLIP_ADDR##*:}" 2>/dev/null
    fi
}

# Fetch JSON endpoint (text-safe, small payloads only)
_cc_clip_fetch_json() {
    local path="$1"
    local token
    token=$(_cc_clip_read_token) || return 12
    local timeout_s
    timeout_s=$(awk "BEGIN {printf \"%%f\", ${CC_CLIP_FETCH_TIMEOUT_MS}/1000}")
    local session_hdr
    session_hdr=$(_cc_clip_session_header)
    _cc_clip_curl_config "$token" "$session_hdr" | curl -sf --max-time "$timeout_s" \
        -K - \
        "http://${CC_CLIP_ADDR}${path}"
}

# Fetch binary to temp file, then cat to stdout (preserves NUL bytes, allows fallback)
_cc_clip_fetch_binary() {
    local path="$1"
    local token
    token=$(_cc_clip_read_token) || return 12
    local timeout_s
    timeout_s=$(awk "BEGIN {printf \"%%f\", ${CC_CLIP_FETCH_TIMEOUT_MS}/1000}")
    local session_hdr
    session_hdr=$(_cc_clip_session_header)
    local tmpfile
    tmpfile=$(mktemp 2>/dev/null) || return 20
    if _cc_clip_curl_config "$token" "$session_hdr" | curl -sf --max-time "$timeout_s" \
        -o "$tmpfile" \
        -K - \
        "http://${CC_CLIP_ADDR}${path}"; then
        # Guard against empty response (e.g. HTTP 204 No Content)
        if [ ! -s "$tmpfile" ]; then
            _cc_clip_log "fetch returned empty body"
            rm -f "$tmpfile"
            return 10
        fi
        cat "$tmpfile"
        rm -f "$tmpfile"
        return 0
    else
        local rc=$?
        rm -f "$tmpfile"
        return $rc
    fi
}

# Forward a captured clipboard write to the LOCAL machine, byte-exact
# (--data-binary from a file: no shell-variable NUL/newline mangling).
_cc_clip_post_text() {
    local file="$1"
    local token
    token=$(_cc_clip_read_token) || return 12
    local timeout_s
    timeout_s=$(awk "BEGIN {printf \"%%f\", ${CC_CLIP_FETCH_TIMEOUT_MS}/1000}")
    local session_hdr
    session_hdr=$(_cc_clip_session_header)
    _cc_clip_curl_config "$token" "$session_hdr" | curl -sf --max-time "$timeout_s" \
        -X POST -H "Content-Type: text/plain; charset=utf-8" \
        --data-binary @"$file" \
        -K - \
        "http://${CC_CLIP_ADDR}/clipboard/text" >/dev/null
}

# Classify the invocation by parsing argv tokens, never by the order of the
# joined string: Claude Code 2.1.330+ sends "-o -t TARGETS" where earlier
# versions sent "-t TARGETS -o", and order-sensitive globs routed the new
# shape to the text-read branch, so image paste silently failed (upstream
# ShunmeiCho/cc-clip#197). "$@" itself stays untouched for the fallback.
_cc_clip_sel=""
_cc_clip_target=""
_cc_clip_out=0
_cc_clip_read_supported=1
_cc_clip_want=""
for _cc_clip_arg in "$@"; do
    # An option cannot supply another option's value. In particular, do not
    # consume -o as a target and accidentally enter the clipboard write path.
    if [ -n "$_cc_clip_want" ]; then
        case "$_cc_clip_arg" in
            -*) _cc_clip_fallback "$@" ;;
        esac
    fi
    case "$_cc_clip_want" in
        sel) _cc_clip_sel="$_cc_clip_arg"; _cc_clip_want=""; continue ;;
        target) _cc_clip_target="$_cc_clip_arg"; _cc_clip_want=""; continue ;;
        skip) _cc_clip_want=""; continue ;;
    esac
    case "$_cc_clip_arg" in
        -selection) _cc_clip_want=sel ;;
        -t|-target) _cc_clip_want=target ;;
        -d|-display|-l|-loops) _cc_clip_want=skip ;;
        -o|-out) _cc_clip_out=1 ;;
        -silent|-quiet|-verbose) ;;
        *) _cc_clip_read_supported=0 ;;
    esac
done

_cc_clip_kind="passthrough"
# An option left without its value is malformed: let the real xclip decide.
if [ -z "$_cc_clip_want" ] && [ "$_cc_clip_sel" = "clipboard" ]; then
    if [ "$_cc_clip_out" -eq 0 ]; then
        _cc_clip_kind="write"
    elif [ "$_cc_clip_read_supported" -eq 1 ]; then
        case "$_cc_clip_target" in
            TARGETS) _cc_clip_kind="targets" ;;
            image/*) _cc_clip_kind="image" ;;
            ""|UTF8_STRING|TEXT|STRING|text/plain*) _cc_clip_kind="text" ;;
            *) ;; # other targets (text/html, ...) pass through
        esac
    fi
fi

case "$_cc_clip_kind" in
    targets)
        # Claude checks clipboard targets
        _cc_clip_log "intercepting TARGETS check"
        if _cc_clip_probe; then
            RESULT=$(_cc_clip_fetch_json "/clipboard/type" 2>/dev/null) || {
                _cc_clip_log "fetch type failed, exit=$?"
                _cc_clip_fallback "$@"
            }
            TYPE=$(echo "$RESULT" | grep -o '"type":"[^"]*"' | head -1 | cut -d'"' -f4)
            if [ "$TYPE" = "image" ]; then
                FORMAT=$(echo "$RESULT" | grep -o '"format":"[^"]*"' | head -1 | cut -d'"' -f4)
                echo "image/${FORMAT:-png}"
                exit 0
            fi
            if [ "$TYPE" = "text" ]; then
                echo "UTF8_STRING"
                echo "TEXT"
                echo "STRING"
                exit 0
            fi
            _cc_clip_fallback "$@"
        else
            _cc_clip_log "tunnel not reachable"
            _cc_clip_fallback "$@"
        fi
        ;;

    image)
        # Claude reads clipboard image — fetch to temp file then cat (binary-safe + fallback-safe)
        _cc_clip_log "intercepting image read"
        if _cc_clip_probe; then
            if _cc_clip_fetch_binary "/clipboard/image"; then
                exit 0
            fi
            _cc_clip_log "fetch image failed, falling back"
            _cc_clip_fallback "$@"
        else
            _cc_clip_log "tunnel not reachable"
            _cc_clip_fallback "$@"
        fi
        ;;

    text)
        # Clipboard text read (no target, or a plain-text target).
        _cc_clip_log "intercepting text read"
        if _cc_clip_probe; then
            if _cc_clip_fetch_binary "/clipboard/text"; then
                exit 0
            fi
            _cc_clip_log "fetch text failed, falling back"
            _cc_clip_fallback "$@"
        else
            _cc_clip_log "tunnel not reachable"
            _cc_clip_fallback "$@"
        fi
        ;;

    write)
        # Clipboard WRITE (xclip's default mode is -in: stdin -> selection).
        # This is the reverse-clipboard transparent path (#128 phase 2):
        # remote tools that copy via xclip (neovim unnamedplus, tmux
        # copy-command, TUI copy actions) land on the LOCAL clipboard too.
        # Unrecognized READ shapes carrying -o must keep the old fallback,
        # so scan argv for the output flag first. The same scan rejects a FILE
        # argument (xclip reads the named file instead of stdin): "cat > tmp"
        # below would block forever waiting for an EOF that never comes, and
        # neither the real xclip nor the fallback would ever run.
        _cc_clip_skip=0
        for _cc_clip_arg in "$@"; do
            if [ "$_cc_clip_skip" -eq 1 ]; then _cc_clip_skip=0; continue; fi
            case "$_cc_clip_arg" in
                -o|-out) _cc_clip_fallback "$@" ;;
                -selection|-sel|-t|-target|-d|-display|-l|-loops) _cc_clip_skip=1 ;;
                -*) ;;
                *) _cc_clip_fallback "$@" ;;
            esac
        done
        _cc_clip_log "intercepting clipboard write (dual-write)"
        _cc_clip_wtmp=$(mktemp 2>/dev/null) || _cc_clip_fallback "$@"
        cat > "$_cc_clip_wtmp"
        # Best-effort local forward; the REMOTE clipboard behavior below is
        # never blocked by it.
        _cc_clip_forwarded=0
        if _cc_clip_probe && _cc_clip_post_text "$_cc_clip_wtmp"; then
            _cc_clip_forwarded=1
            _cc_clip_log "forwarded to local clipboard"
        else
            _cc_clip_log "local forward failed or tunnel down"
        fi
        # Replay into the real xclip so the remote clipboard is populated
        # exactly as without the shim. xclip daemonizes to own the selection,
        # so this returns promptly.
        _cc_clip_real_rc=0
        if _cc_clip_wreal="$(_cc_clip_resolve_real_xclip)"; then
            "$_cc_clip_wreal" "$@" < "$_cc_clip_wtmp" || _cc_clip_real_rc=$?
        else
            _cc_clip_real_rc=127
        fi
        rm -f "$_cc_clip_wtmp"
        # Success if EITHER side took the copy: a headless remote (no real
        # xclip / no DISPLAY) with a working tunnel is the primary use case,
        # and must not fail the caller.
        if [ "$_cc_clip_real_rc" -eq 0 ] || [ "$_cc_clip_forwarded" -eq 1 ]; then
            exit 0
        fi
        exit "$_cc_clip_real_rc"
        ;;

    *)
        # All other invocations: pass through
        _cc_clip_fallback "$@"
        ;;
esac
`

func XclipShim(port int, realXclipPath string) string {
	return fmt.Sprintf(xclipShimTemplate, port, realXclipPath)
}

const wlPasteShimTemplate = `#!/bin/bash
# cc-clip wl-paste shim - intercepts Claude Code clipboard calls (Wayland)
# Installed by: cc-clip install
# Remove with:  cc-clip uninstall

set -euo pipefail

CC_CLIP_PORT="${CC_CLIP_PORT:-%d}"
CC_CLIP_ADDR="127.0.0.1:${CC_CLIP_PORT}"
CC_CLIP_TOKEN_FILE="${CC_CLIP_TOKEN_FILE:-${HOME}/.cache/cc-clip/session.token}"
CC_CLIP_SESSION_FILE="${CC_CLIP_SESSION_FILE:-${HOME}/.cache/cc-clip/session.id}"
CC_CLIP_PROBE_TIMEOUT_MS="${CC_CLIP_PROBE_TIMEOUT_MS:-500}"
CC_CLIP_FETCH_TIMEOUT_MS="${CC_CLIP_FETCH_TIMEOUT_MS:-5000}"
REAL_WL_PASTE="%s"
_CC_CLIP_SELF_PATH="${BASH_SOURCE[0]:-$0}"
case "$_CC_CLIP_SELF_PATH" in
    */*) _CC_CLIP_SELF_DIR="${_CC_CLIP_SELF_PATH%%/*}" ;;
    *) _CC_CLIP_SELF_DIR="$(pwd)" ;;
esac
if ! _CC_CLIP_SELF_DIR="$(cd "$_CC_CLIP_SELF_DIR" 2>/dev/null && pwd)"; then
    _CC_CLIP_SELF_DIR="$(pwd)"
fi
_CC_CLIP_SELF_FILE="$_CC_CLIP_SELF_DIR/${_CC_CLIP_SELF_PATH##*/}"

_cc_clip_log() {
    if [ "${CC_CLIP_DEBUG:-}" = "1" ]; then
        echo "cc-clip-shim: $*" >&2
    fi
}

_cc_clip_resolve_real_wl_paste() {
    if [ -n "${REAL_WL_PASTE:-}" ] && [ -x "$REAL_WL_PASTE" ]; then
        local real_parent real_name real_dir real_path
        case "$REAL_WL_PASTE" in
            */*) real_parent="${REAL_WL_PASTE%%/*}"; real_name="${REAL_WL_PASTE##*/}" ;;
            *) real_parent="."; real_name="$REAL_WL_PASTE" ;;
        esac
        real_dir="$(cd "$real_parent" 2>/dev/null && pwd)" || real_dir=""
        real_path="$real_dir/$real_name"
        if [ "$real_path" != "$_CC_CLIP_SELF_FILE" ]; then
            printf '%%s\n' "$REAL_WL_PASTE"
            return 0
        fi
    fi

    local old_ifs="$IFS"
    IFS=:
    local dir
    for dir in $PATH; do
        [ -n "$dir" ] || dir="."
        local abs_dir
        abs_dir="$(cd "$dir" 2>/dev/null && pwd)" || continue
        [ "$abs_dir" = "$_CC_CLIP_SELF_DIR" ] && continue
        if [ -x "$abs_dir/wl-paste" ] && [ ! -d "$abs_dir/wl-paste" ]; then
            IFS="$old_ifs"
            printf '%%s\n' "$abs_dir/wl-paste"
            return 0
        fi
    done
    IFS="$old_ifs"
    return 1
}

_cc_clip_fallback() {
    local real_wl_paste
    if ! real_wl_paste="$(_cc_clip_resolve_real_wl_paste)"; then
        echo "cc-clip-shim: real wl-paste binary not found; install wl-paste or remove the cc-clip shim" >&2
        exit 127
    fi
    _cc_clip_log "falling back to real wl-paste: $real_wl_paste $*"
    exec "$real_wl_paste" "$@"
}

_cc_clip_read_token() {
    if [ ! -f "$CC_CLIP_TOKEN_FILE" ]; then
        return 1
    fi
    cat "$CC_CLIP_TOKEN_FILE"
}

_cc_clip_session_header() {
    if [ -f "$CC_CLIP_SESSION_FILE" ]; then
        echo "X-CC-Clip-Session: $(cat "$CC_CLIP_SESSION_FILE" 2>/dev/null)"
    fi
}

_cc_clip_curl_config() {
    local token="$1"
    local session_hdr="${2:-}"
    printf 'header = "Authorization: Bearer %%s"\n' "$token"
    printf 'header = "User-Agent: cc-clip/0.1"\n'
    if [ -n "$session_hdr" ]; then
        printf 'header = "%%s"\n' "$session_hdr"
    fi
}

_cc_clip_probe() {
    if command -v nc >/dev/null 2>&1; then
        nc -z -w 1 "${CC_CLIP_ADDR%%%%:*}" "${CC_CLIP_ADDR##*:}" 2>/dev/null
    else
        bash -c "echo >/dev/tcp/${CC_CLIP_ADDR%%%%:*}/${CC_CLIP_ADDR##*:}" 2>/dev/null
    fi
}

_cc_clip_fetch_json() {
    local path="$1"
    local token
    token=$(cat "$CC_CLIP_TOKEN_FILE" 2>/dev/null) || return 12
    local timeout_s
    timeout_s=$(awk "BEGIN {printf \"%%f\", ${CC_CLIP_FETCH_TIMEOUT_MS}/1000}")
    local session_hdr
    session_hdr=$(_cc_clip_session_header)
    _cc_clip_curl_config "$token" "$session_hdr" | curl -sf --max-time "$timeout_s" \
        -K - \
        "http://${CC_CLIP_ADDR}${path}"
}

_cc_clip_fetch_binary() {
    local path="$1"
    local token
    token=$(cat "$CC_CLIP_TOKEN_FILE" 2>/dev/null) || return 12
    local timeout_s
    timeout_s=$(awk "BEGIN {printf \"%%f\", ${CC_CLIP_FETCH_TIMEOUT_MS}/1000}")
    local session_hdr
    session_hdr=$(_cc_clip_session_header)
    local tmpfile
    tmpfile=$(mktemp 2>/dev/null) || return 20
    if _cc_clip_curl_config "$token" "$session_hdr" | curl -sf --max-time "$timeout_s" \
        -o "$tmpfile" \
        -K - \
        "http://${CC_CLIP_ADDR}${path}"; then
        # Guard against empty response (e.g. HTTP 204 No Content)
        if [ ! -s "$tmpfile" ]; then
            _cc_clip_log "fetch returned empty body"
            rm -f "$tmpfile"
            return 10
        fi
        cat "$tmpfile"
        rm -f "$tmpfile"
        return 0
    else
        local rc=$?
        rm -f "$tmpfile"
        return $rc
    fi
}

ARGS="$*"

# Claude also probes with -l; Kimi reads with -t image (a generic type).
# Inspect actual argv tokens so -lh, --list, and imagefoo stay unmatched.
# Keep the original argv untouched for fallback.
_cc_clip_kind=""
_cc_clip_prev=""
for _cc_clip_arg in "$@"; do
    if [ "$_cc_clip_arg" = "-l" ]; then
        _cc_clip_kind="list"
    elif [ "$_cc_clip_prev" = "-t" ] && [ "$_cc_clip_arg" = "image" ] && [ "$_cc_clip_kind" != "list" ]; then
        _cc_clip_kind="image"
    fi
    _cc_clip_prev="$_cc_clip_arg"
done
case "$_cc_clip_kind:$ARGS" in
    list:*|*"--list-types"*)
        # Type listing (Claude)
        _cc_clip_log "intercepting type listing"
        if _cc_clip_probe; then
            RESULT=$(_cc_clip_fetch_json "/clipboard/type" 2>/dev/null) || {
                _cc_clip_fallback "$@"
            }
            TYPE=$(echo "$RESULT" | grep -o '"type":"[^"]*"' | head -1 | cut -d'"' -f4)
            if [ "$TYPE" = "image" ]; then
                FORMAT=$(echo "$RESULT" | grep -o '"format":"[^"]*"' | head -1 | cut -d'"' -f4)
                echo "image/${FORMAT:-png}"
                exit 0
            fi
            if [ "$TYPE" = "text" ]; then
                echo "text/plain"
                exit 0
            fi
            _cc_clip_fallback "$@"
        else
            _cc_clip_fallback "$@"
        fi
        ;;

    image:*|*"--type"*"image/"*|*"-t image/"*)
        # Image read (Claude --type / opencode -t) — fetch to temp file then cat
        # (binary-safe + fallback-safe)
        _cc_clip_log "intercepting image read"
        if _cc_clip_probe; then
            if _cc_clip_fetch_binary "/clipboard/image"; then
                exit 0
            fi
            _cc_clip_log "fetch image failed, falling back"
            _cc_clip_fallback "$@"
        else
            _cc_clip_fallback "$@"
        fi
        ;;

    *"--type"*"text/"*|*"-t text/"*|":")
        # Text read (typed or default wl-paste)
        _cc_clip_log "intercepting text read"
        if _cc_clip_probe; then
            if _cc_clip_fetch_binary "/clipboard/text"; then
                exit 0
            fi
            _cc_clip_log "fetch text failed, falling back"
            _cc_clip_fallback "$@"
        else
            _cc_clip_fallback "$@"
        fi
        ;;

    *)
        _cc_clip_fallback "$@"
        ;;
esac
`

func WlPasteShim(port int, realWlPastePath string) string {
	return fmt.Sprintf(wlPasteShimTemplate, port, realWlPastePath)
}

// TemplateFingerprint identifies the shim templates this binary would install.
//
// It is derived from the template text itself rather than a hand-maintained
// version constant, so it cannot be forgotten: any edit to any shim body
// changes the fingerprint, and every host whose recorded fingerprint differs
// gets the new script on its next connect.
func TemplateFingerprint() string {
	sum := sha256.Sum256([]byte(xclipShimTemplate + wlPasteShimTemplate + wlCopyShimTemplate))
	return hex.EncodeToString(sum[:8])
}
