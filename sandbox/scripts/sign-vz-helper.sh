#!/bin/sh
# Sign and notarize the release helper on the Apple Silicon signing machine.
set -eu
helper=${1:?usage: sign-vz-helper.sh PATH}
: "${APPLE_SIGNING_IDENTITY:?Developer ID Application identity required}"
: "${APPLE_NOTARY_PROFILE:?notarytool keychain profile required}"
dir=$(CDPATH= cd -- "$(dirname "$0")/../.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
codesign --force --options runtime --timestamp --entitlements "$dir/cmd/basalt-vz-helper/entitlements.plist" --sign "$APPLE_SIGNING_IDENTITY" "$helper"
codesign --verify --strict "$helper"
codesign -d --entitlements - --xml "$helper" > "$work/entitlements.plist"
test "$(plutil -extract com.apple.security.virtualization raw -expect bool "$work/entitlements.plist")" = true
ditto -c -k --keepParent "$helper" "$work/helper.zip"
xcrun notarytool submit "$work/helper.zip" --keychain-profile "$APPLE_NOTARY_PROFILE" --wait --output-format json > "$work/notary.json"
test "$(plutil -extract status raw "$work/notary.json")" = Accepted
codesign --verify --strict "$helper"
