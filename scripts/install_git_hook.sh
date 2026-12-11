#!/bin/sh

set -eu

ROOT=$(git rev-parse --show-toplevel)
HOOK="$ROOT/.git/hooks/pre-commit"

cat > "$HOOK" <<EOF
#!/bin/sh
exec "$ROOT/scripts/pre-commit.sh"
EOF

chmod +x "$HOOK" "$ROOT/scripts/local_checks.sh" "$ROOT/scripts/pre-commit.sh"
echo "Installed pre-commit hook at $HOOK"
