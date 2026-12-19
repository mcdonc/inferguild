set -eu
MODELS_BLOCK='  "models": [
    {"id": "m1"},
    {"id": "m1"}
  ]'
seen=
set -f
for m in $(printf '%s\n' "$MODELS_BLOCK" | tr '\n\t' '  ' |
  grep -Eo '"id"[[:space:]]*:[[:space:]]*"[^"]*"' |
  sed 's/.*"id"[[:space:]]*:[[:space:]]*"//; s/"$//'); do
  for dup in $seen; do
    [ "$m" = "$dup" ] && die "repeats $m"
  done
  seen="$seen $m"
done
set +f
