#!/usr/bin/env bash

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"

echo "Running credential scan"
./scripts/scan-secrets.sh

echo "Running backend checks"
python3 -B -m unittest scripts/test_generate_speech156_fixtures.py
unformatted="$(find cmd internal -name '*.go' -type f -print0 | xargs -0 gofmt -l)"
if [[ -n "$unformatted" ]]; then
  echo "Go files require formatting:"
  echo "$unformatted"
  exit 1
fi
go list ./... | grep -v '/frontend/node_modules/' | xargs go vet
# PostgreSQL integration packages share TEST_DATABASE_URL and include schema
# migration tests, so run packages serially while keeping test-level concurrency.
go list ./... | grep -v '/frontend/node_modules/' | xargs go test -p 1 -race
# Production uses prepared statements; the default test mode inlines parameters
# and hides Postgres type-inference errors. Run the database packages both ways.
if [[ -n "${TEST_DATABASE_URL:-}" ]]; then
  separator='?'
  [[ "$TEST_DATABASE_URL" == *\?* ]] && separator='&'
  TEST_DATABASE_URL="${TEST_DATABASE_URL}${separator}default_query_exec_mode=cache_statement" go test -p 1 ./internal/...
fi

echo "Running frontend checks"
(
  cd frontend
  npm ci
  npm run lint
  npm run test
  npm run build
  npm run audit:prod
)

echo "Checking passkey domain association"
python3 scripts/verify-passkey-domain.py

if [[ -x android/gradlew ]]; then
  echo "Running Android source preflight"
  ./scripts/android-release-preflight.sh

  android_sdk_root="${ANDROID_HOME:-${ANDROID_SDK_ROOT:-}}"
  if [[ -z "$android_sdk_root" && "$(uname -s)" == "Darwin" && -d "$HOME/Library/Android/sdk" ]]; then
    android_sdk_root="$HOME/Library/Android/sdk"
  fi
  if [[ -n "$android_sdk_root" && -d "$android_sdk_root" ]]; then
    echo "Running Android lint, tests, and debug build"
    (
      cd android
      ANDROID_HOME="$android_sdk_root" CI=true ./gradlew --no-daemon lint testDebugUnitTest assembleDebug
    )
  else
    echo "Skipping Android SDK checks because no Android SDK is configured"
  fi
fi

if [[ "$(uname -s)" == "Darwin" ]] && command -v xcodebuild >/dev/null 2>&1; then
  echo "Running iOS build and tests"
  ./scripts/ios-release-preflight.sh

  simulator_id="${IOS_SIMULATOR_ID:-$(xcrun simctl list devices available -j | ruby -rjson -e '
    devices = JSON.parse(STDIN.read).fetch("devices").values.flatten
    # Reuse a booted simulator when possible. Starting a second CoreSimulator
    # runtime while another is active can leave Xcode waiting indefinitely for
    # a test runner to materialize. CI can still pin a device explicitly with
    # IOS_SIMULATOR_ID.
    preferred = devices.find do |device|
      device["state"] == "Booted" && device["name"].to_s.start_with?("iPhone")
    end
    preferred ||= devices.find { |device| device["name"] == "iPhone 16 Pro" }
    selected = preferred || devices.find { |device| device["name"].to_s.start_with?("iPhone") }
    abort "No available iPhone simulator found" unless selected
    puts selected.fetch("udid")
  ')}"

  derived_data="${TMPDIR:-/tmp}/media-tools-gate-derived-data"
  result_bundle="${TMPDIR:-/tmp}/media-tools-gate.xcresult"
  rm -rf "$derived_data" "$result_bundle"

  simulator_state="$(xcrun simctl list devices available -j | ruby -rjson -e '
    target = ARGV.fetch(0)
    device = JSON.parse(STDIN.read).fetch("devices").values.flatten.find { |entry| entry["udid"] == target }
    abort "Selected simulator is no longer available: #{target}" unless device
    puts device.fetch("state")
  ' "$simulator_id")"
  started_simulator=false
  claimed_simulator=false

  simulator_state_of() {
    xcrun simctl list devices -j | ruby -rjson -e '
      target = ARGV.fetch(0)
      device = JSON.parse(STDIN.read).fetch("devices").values.flatten.find { |entry| entry["udid"] == target }
      puts device ? device.fetch("state") : "missing"
    ' "$1"
  }

  cleanup_simulator() {
    if [[ "$started_simulator" == "true" ]]; then
      if xcrun simctl shutdown "$simulator_id" 2>/dev/null ||
        [[ "$(simulator_state_of "$simulator_id")" == "Shutdown" ]]; then
        started_simulator=false
      else
        printf 'Could not shut down owned simulator %s; keeping its lifecycle claim active.\n' "$simulator_id" >&2
      fi
    fi

    if [[ "$claimed_simulator" == "true" && "$started_simulator" == "false" ]]; then
      if dev-lifecycle release simulator "$simulator_id" \
        --session "$SHIMIZU_DEV_SESSION_ID" >/dev/null 2>&1; then
        claimed_simulator=false
      else
        printf 'Simulator %s is off, but its lifecycle claim could not be released.\n' "$simulator_id" >&2
      fi
    fi
  }
  trap cleanup_simulator EXIT

  # A simulator another process is already booting is borrowed, like a booted one.
  if [[ "$simulator_state" != "Booted" && "$simulator_state" != "Booting" ]]; then
    xcrun simctl boot "$simulator_id"
    started_simulator=true

    if [[ -n "${SHIMIZU_DEV_SESSION_ID:-}" ]] && command -v dev-lifecycle >/dev/null 2>&1; then
      dev-lifecycle claim simulator "$simulator_id" \
        --session "$SHIMIZU_DEV_SESSION_ID" \
        --reason "Media Tools gate iOS verification"
      claimed_simulator=true
    fi
  fi

  xcrun simctl bootstatus "$simulator_id" -b

  xcodebuild \
    -project ios/MediaTools/MediaTools.xcodeproj \
    -scheme MediaTools \
    -destination "platform=iOS Simulator,id=$simulator_id" \
    -derivedDataPath "$derived_data" \
    -resultBundlePath "$result_bundle" \
    -only-testing:MediaToolsTests \
    -parallel-testing-enabled NO \
    test \
    CODE_SIGNING_ALLOWED=NO \
    -quiet

  app_path="$derived_data/Build/Products/Debug-iphonesimulator/MediaTools.app"
  bundle_id="$(plutil -extract CFBundleIdentifier raw "$app_path/Info.plist")"
  if [[ "$bundle_id" != "com.ShimizuTechnology.MediaTools" ]]; then
    echo "Unexpected iOS bundle identifier: $bundle_id"
    exit 1
  fi

  xcrun simctl install "$simulator_id" "$app_path"
  xcrun simctl launch --terminate-running-process "$simulator_id" "$bundle_id"
  xcrun simctl terminate "$simulator_id" "$bundle_id"
  cleanup_simulator
  if [[ "$started_simulator" == "true" || "$claimed_simulator" == "true" ]]; then
    echo "Owned simulator cleanup did not complete; leaving the EXIT trap active for one retry." >&2
    exit 1
  fi
  trap - EXIT
else
  echo "Skipping iOS checks because this host does not provide Xcode"
fi

echo "Gate passed"
