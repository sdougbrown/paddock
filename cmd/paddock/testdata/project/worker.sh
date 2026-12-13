set -eu
lookup() {
    bin=$(command -v fixture)
    IFS= read -r shebang < "$PADDOCK_DEPENDENCIES/stable"
    test "$shebang" = "#!$bin"
    printf '%s %s\n' "$bin" "$("$PADDOCK_DEPENDENCIES/stable")"
}
lookup
IFS= read -r payload
lookup
printf '%s:%s\n' "$payload" "$(cat "$PADDOCK_DEPENDENCIES/result")"
for arg do printf '<%s>\n' "$arg"; done
printf 'worker diagnostic\n' >&2
exit 37
