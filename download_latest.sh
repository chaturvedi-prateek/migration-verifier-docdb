#!/bin/sh

set -eu

filename=migration_verifier

REPOSITORY=${GITHUB_REPOSITORY:-chaturvedi-prateek/migration-verifier-docdb}
RELEASE_URL="https://api.github.com/repos/${REPOSITORY}/releases/latest"

SYSTEM=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$SYSTEM" in
    darwin)
        OS=darwin
        ;;
    linux)
        OS=linux
        ;;
    *)
        echo >&2 "Unsupported operating system: $SYSTEM"
        exit 1
        ;;
esac

ARCH=$(uname -m)

echo "Looks like you’re running $OS on $ARCH."

case "$ARCH" in
    x86_64)
        ARCH=amd64
        ;;
    aarch64)
        ARCH=arm64
        ;;
esac

MANIFEST=$(curl -fsSL "$RELEASE_URL")

if ! VERSION=$(printf "%s" "$MANIFEST" | jq -er .name); then
    echo >&2 "Invalid GitHub release response from $RELEASE_URL"
    exit 1
fi

echo "Latest release: $VERSION"

ALL_URLS=$(printf "%s" "$MANIFEST" \
    | jq -r '.assets[] | .browser_download_url' \
)

DOWNLOAD_URL=$(echo "$ALL_URLS" \
    | grep "_${OS}_" | grep "_$ARCH" ||: \
)

if [ -z "$DOWNLOAD_URL" ]; then
    echo >&2 "No download URL found for $OS/$ARCH:"
    echo >&2 "$ALL_URLS"
    exit 1
fi

echo "Downloading $DOWNLOAD_URL …"

curl -fsSL "$DOWNLOAD_URL" | tar -xvzf -

if [ ! -f "$filename" ]; then
    echo >&2 "❌ No “${filename}” found in $DOWNLOAD_URL … ??"
    exit 1
fi

echo "✅ Migration Verifier $VERSION is now saved as $filename."
