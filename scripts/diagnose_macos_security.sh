#!/bin/zsh
set -euo pipefail
umask 077
source "${0:A:h}/lib.sh"
OUT="${1:-/tmp/macpowerlab_security_diagnostics_$(date +%Y%m%d_%H%M%S).txt}"
OUT_DIR="${OUT:h}"
OUT_NAME="${OUT:t}"
[[ -d "$OUT_DIR" ]] || { echo "Diagnostics directory does not exist: $OUT_DIR" >&2; exit 1; }
[[ ! -d "$OUT" ]] || { echo "Diagnostics output must be a file path: $OUT" >&2; exit 1; }
TMP_OUT=$(mktemp "$OUT_DIR/.${OUT_NAME}.XXXXXXXX")
cleanup() {
  [[ -n "${TMP_OUT:-}" && -e "$TMP_OUT" ]] && /bin/rm -f "$TMP_OUT"
}
trap cleanup EXIT HUP INT TERM
{
  echo "MacPowerLab security diagnostics"
  echo "Created: $(date)"
  echo "macOS: $(sw_vers -productVersion 2>/dev/null) ($(sw_vers -buildVersion 2>/dev/null))"
  echo "Architecture: $(uname -m)"
  echo
  for target in "$ROOT/bin/macpowerlab" "$ROOT/dist/MacPowerLab.app"; do
    echo "===== $target ====="
    if [[ ! -e "$target" ]]; then echo "missing"; echo; continue; fi
    ls -ld "$target"
    echo "-- xattr --"; xattr -l "$target" 2>&1 || true
    echo "-- codesign --"; codesign -dv --verbose=4 "$target" 2>&1 || true
    echo "-- verify --"; codesign --verify --deep --strict --verbose=4 "$target" 2>&1 || true
    echo "-- Gatekeeper --"; spctl --assess --type execute --verbose=4 "$target" 2>&1 || true
    echo
  done
  echo "===== recent macOS security log ====="
  /usr/bin/log show --last 10m --style compact --predicate '(process == "amfid") OR (process == "syspolicyd") OR (process == "taskgated-helper") OR (eventMessage CONTAINS[c] "macpowerlab")' 2>&1 | tail -300 || true
} | /usr/bin/tee "$TMP_OUT"
# BSD mv -h replaces a destination symlink instead of following one that points
# to a directory. The temporary file and final diagnostic therefore stay 0600.
/bin/mv -fh "$TMP_OUT" "$OUT"
TMP_OUT=""
echo "Diagnostics written: $OUT"
