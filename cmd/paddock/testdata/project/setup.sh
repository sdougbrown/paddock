set -eu
test -z "$(ls -A "$PADDOCK_OUTPUT")"
cat dependency > "$PADDOCK_OUTPUT/result"
printf '#!%s\n' "$(command -v fixture)" > "$PADDOCK_OUTPUT/stable"
chmod 700 "$PADDOCK_OUTPUT/stable"
