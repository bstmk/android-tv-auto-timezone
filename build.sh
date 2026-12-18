#!/usr/bin/env bash
# Build out/tzauto.apk from this source tree.
# Needs: Go 1.22+, a JDK (11+), and an Android SDK with platform 34 and build-tools.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")" && pwd)"
cd "$ROOT"
export ROOT

die() { echo "error: $*" >&2; exit 1; }

read_prop() {
  local file="$1" key="$2"
  [[ -f "$file" ]] || return 1
  local line
  line="$(grep -E "^${key}=" "$file" | tail -1 || true)"
  [[ -n "$line" ]] || return 1
  printf '%s' "${line#*=}"
}

find_sdk() {
  local cand
  if [[ -n "${ANDROID_SDK_ROOT:-}" ]]; then
    echo "$ANDROID_SDK_ROOT"
    return
  fi
  if [[ -n "${ANDROID_HOME:-}" ]]; then
    echo "$ANDROID_HOME"
    return
  fi
  if cand="$(read_prop "$ROOT/local.properties" sdk.dir 2>/dev/null)"; then
    cand="${cand//\\:/:}"
    cand="${cand//\\\\/\\}"
    echo "$cand"
    return
  fi
  for cand in \
    "$ROOT/sdk" \
    "$HOME/Android/Sdk" \
    "$HOME/Library/Android/sdk" \
    /usr/local/lib/android/sdk
  do
    if [[ -d "$cand" ]]; then
      echo "$cand"
      return
    fi
  done
  die "Android SDK not found. Set ANDROID_HOME or ANDROID_SDK_ROOT, or put sdk.dir in local.properties."
}

newest_build_tools() {
  local sdk="$1"
  local dir
  if [[ -d "$sdk/build-tools" ]]; then
    dir="$(python3 "$ROOT/scripts/newest-dir.py" "$sdk/build-tools")"
    if [[ -n "$dir" ]]; then
      echo "$dir"
      return
    fi
  fi
  return 1
}

find_named() {
  local name="$1"
  shift
  local p
  for p in "$@"; do
    if [[ -n "$p" && -f "$p" ]]; then
      echo "$p"
      return
    fi
  done
  # Last resort: search the SDK tree (covers unusual layouts).
  p="$(python3 -c "import os,sys; root=sys.argv[1]; name=sys.argv[2];
hits=[]
for dp, dns, fns in os.walk(root):
    if name in fns:
        hits.append(os.path.join(dp, name)); break
print(hits[0] if hits else '')" "$SDK" "$name")"
  [[ -n "$p" ]] || die "missing tool $name in the Android SDK"
  echo "$p"
}

find_java() {
  if [[ -n "${JAVA_HOME:-}" && -x "$JAVA_HOME/bin/java" ]]; then
    return
  fi
  local cand
  if [[ -x "$SDK/jdk-21.0.13+9/bin/java" ]]; then
    JAVA_HOME="$SDK/jdk-21.0.13+9"
    return
  fi
  shopt -s nullglob
  for cand in "$SDK"/jdk-*; do
    if [[ -x "$cand/bin/java" ]]; then
      shopt -u nullglob
      JAVA_HOME="$cand"
      return
    fi
  done
  shopt -u nullglob
  local java_bin
  java_bin="$(command -v java || true)"
  if [[ -n "$java_bin" ]]; then
    if command -v /usr/libexec/java_home >/dev/null 2>&1; then
      JAVA_HOME="$(/usr/libexec/java_home 2>/dev/null || true)"
    fi
    if [[ -z "${JAVA_HOME:-}" ]]; then
      JAVA_HOME="$(cd "$(dirname "$java_bin")/.." && pwd)"
    fi
    return
  fi
  die "Java not found. Set JAVA_HOME to a JDK 11 or newer."
}

command -v go >/dev/null || die "Go is not installed (need 1.22 or newer)."
command -v python3 >/dev/null || die "python3 is required to assemble the APK."

SDK="$(find_sdk)"
find_java
export JAVA_HOME
export PATH="$JAVA_HOME/bin:$PATH"
command -v java >/dev/null || die "java not on PATH"
command -v javac >/dev/null || die "javac not on PATH (need a JDK, not just a JRE)"
command -v keytool >/dev/null || die "keytool not on PATH"

BT_DIR=""
if BT_DIR="$(newest_build_tools "$SDK")"; then
  :
fi

AAPT2="$(find_named aapt2 ${BT_DIR:+"$BT_DIR/aapt2"})"
D8="$(find_named d8 ${BT_DIR:+"$BT_DIR/d8"} ${BT_DIR:+"$BT_DIR/d8.jar"})"
APKSIGNER="$(find_named apksigner ${BT_DIR:+"$BT_DIR/apksigner"})"
ZIPALIGN="$(find_named zipalign ${BT_DIR:+"$BT_DIR/zipalign"})"

ANDROID_JAR=""
for cand in \
  "$SDK/platforms/android-34/android.jar" \
  "$SDK/platforms/android-35/android.jar" \
  "$SDK/platforms/android-33/android.jar"
do
  if [[ -f "$cand" ]]; then
    ANDROID_JAR="$cand"
    break
  fi
done
if [[ -z "$ANDROID_JAR" ]]; then
  ANDROID_JAR="$(python3 -c "import os,sys; root=sys.argv[1];
hits=[]
for dp, dns, fns in os.walk(root):
    if 'android.jar' in fns:
        hits.append(os.path.join(dp, 'android.jar')); break
print(hits[0] if hits else '')" "$SDK")"
fi
[[ -n "$ANDROID_JAR" && -f "$ANDROID_JAR" ]] || die "android.jar not found (install Android platform 34)."

echo "JAVA_HOME=$JAVA_HOME"
java -version
echo "SDK=$SDK"
echo "aapt2=$AAPT2"
echo "android.jar=$ANDROID_JAR"

# ADB key used by the app to talk to local adbd. Generated here if missing;
# never committed. You can also copy an existing authorized key into keys/.
mkdir -p "$ROOT/keys" "$ROOT/android/assets"
if [[ ! -f "$ROOT/keys/adbkey" || ! -f "$ROOT/keys/adbkey.pub" ]]; then
  echo "Generating a dedicated ADB key in keys/ (gitignored)..."
  go run "$ROOT/scripts/gen-adb-key.go" "$ROOT/keys/adbkey"
fi
cp -f "$ROOT/keys/adbkey" "$ROOT/android/assets/adbkey"
cp -f "$ROOT/keys/adbkey.pub" "$ROOT/android/assets/adbkey.pub"
chmod 600 "$ROOT/android/assets/adbkey"

# Native helper, packaged as a JNI lib so SELinux treats it as executable.
build_go() {
  local arch="$1" out="$2"
  case "$arch" in
    armeabi-v7a)
      mkdir -p "$(dirname "$out")"
      env CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -ldflags="-s -w" -o "$out" .
      ;;
    arm64-v8a)
      mkdir -p "$(dirname "$out")"
      env CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o "$out" .
      ;;
    *) die "unknown abi $arch" ;;
  esac
  chmod 755 "$out"
  ls -l "$out"
}

build_go armeabi-v7a "$ROOT/android/assets/lib/armeabi-v7a/libtzauto.so"
build_go arm64-v8a   "$ROOT/android/assets/lib/arm64-v8a/libtzauto.so"

OUT="$ROOT/out"
rm -rf "$OUT"
mkdir -p "$OUT/res" "$OUT/java" "$OUT/dex" "$OUT/classes"

RES_FLAT="$OUT/res"
while IFS= read -r f; do
  "$AAPT2" compile -o "$RES_FLAT/" "$f"
done < <(find android/res -type f \( -name '*.png' -o -name '*.xml' \) | sort)
# Avoid bash 4 `mapfile` so this runs on macOS's default bash.
FLATS=()
while IFS= read -r f; do
  FLATS+=("$f")
done < <(find "$RES_FLAT" -name '*.flat' | sort)
[[ ${#FLATS[@]} -gt 0 ]] || die "no compiled resources"

"$AAPT2" link \
  -o "$OUT/unsigned-unaligned.apk" \
  -I "$ANDROID_JAR" \
  --manifest android/AndroidManifest.xml \
  --min-sdk-version 21 \
  --target-sdk-version 34 \
  --version-code 6 \
  --version-name 1.5 \
  --auto-add-overlay \
  --java "$OUT/java" \
  "${FLATS[@]}"

mkdir -p "$OUT/java/mk/bst/tzauto"
printf 'package mk.bst.tzauto;\npublic final class BuildInfo {\n    public static final long BUILD_TIME_MS = %s000L;\n}\n' "$(date -u +%s)" > "$OUT/java/mk/bst/tzauto/BuildInfo.java"
find android/src -name '*.java' > "$OUT/sources.list"
find "$OUT/java" -name '*.java' >> "$OUT/sources.list" || true
javac --release 11 -Xlint:-options -cp "$ANDROID_JAR" -d "$OUT/classes" @"$OUT/sources.list"

# Prefer a current R8 if present: older build-tools d8 can crash on JDK 21.
R8_JAR="$(python3 -c "import os,sys; root=sys.argv[1];
cands=[]
for dp, dns, fns in os.walk(root):
    # Keep this shallow-ish; skip huge trees.
    if dp[len(root):].count(os.sep) > 3:
        dns[:] = []
        continue
    for fn in fns:
        if fn.startswith('r8-') and fn.endswith('.jar'):
            cands.append(os.path.join(dp, fn))
cands.sort()
print(cands[-1] if cands else '')" "$SDK")"

if [[ -n "$R8_JAR" ]]; then
  jar cf "$OUT/classes.jar" -C "$OUT/classes" .
  java -cp "$R8_JAR" com.android.tools.r8.D8 --min-api 21 --lib "$ANDROID_JAR" --output "$OUT/dex" "$OUT/classes.jar"
else
  find "$OUT/classes" -name '*.class' > "$OUT/classes.list"
  if [[ "$D8" == *.jar ]]; then
    java -cp "$D8" com.android.tools.r8.D8 --min-api 21 --lib "$ANDROID_JAR" --output "$OUT/dex" @"$OUT/classes.list"
  else
    "$D8" --min-api 21 --lib "$ANDROID_JAR" --output "$OUT/dex" @"$OUT/classes.list"
  fi
fi

python3 - << 'PY'
import os, zipfile
root = os.environ["ROOT"]
out = os.path.join(root, "out")
src = os.path.join(out, "unsigned-unaligned.apk")
dst = os.path.join(out, "withdex.apk")
with zipfile.ZipFile(src, "r") as zin, zipfile.ZipFile(dst, "w") as zout:
    for item in zin.infolist():
        zout.writestr(item, zin.read(item.filename))
    zi = zipfile.ZipInfo("classes.dex")
    zi.compress_type = zipfile.ZIP_DEFLATED
    with open(os.path.join(out, "dex", "classes.dex"), "rb") as f:
        zout.writestr(zi, f.read())
    for name in ("adbkey", "adbkey.pub"):
        path = os.path.join(root, "android", "assets", name)
        zi = zipfile.ZipInfo("assets/" + name)
        zi.compress_type = zipfile.ZIP_DEFLATED
        with open(path, "rb") as f:
            zout.writestr(zi, f.read())
    # Native lib path is executable under SELinux (app_lib_file).
    assets = os.path.join(root, "android", "assets")
    libroot = os.path.join(assets, "lib")
    for dirpath, _, files in os.walk(libroot):
        for fn in files:
            full = os.path.join(dirpath, fn)
            rel = os.path.relpath(full, assets).replace("\\", "/")
            zi = zipfile.ZipInfo(rel)
            zi.compress_type = zipfile.ZIP_STORED
            zi.external_attr = (0o100755 << 16)
            with open(full, "rb") as f:
                zout.writestr(zi, f.read())
print("apk assembled")
PY

"$ZIPALIGN" -f -p 4 "$OUT/withdex.apk" "$OUT/aligned.apk"

# Local debug keystore, generated on first build. Gitignored. Passwords are
# stored in signing/keystore.properties and are never printed.
SIGNING_DIR="$ROOT/signing"
mkdir -p "$SIGNING_DIR"
KS="$SIGNING_DIR/keystore.jks"
KSPROPS="$SIGNING_DIR/keystore.properties"
if [[ ! -f "$KS" ]]; then
  umask 077
  PASS="$(python3 -c 'import secrets,string; alphabet=string.ascii_letters+string.digits; print("".join(secrets.choice(alphabet) for _ in range(32)))')"
  printf 'storePassword=%s\nkeyPassword=%s\nkeyAlias=tzauto\nstoreFile=keystore.jks\n' "$PASS" "$PASS" > "$KSPROPS"
  keytool -genkeypair -noprompt \
    -keystore "$KS" \
    -storepass "$PASS" \
    -keypass "$PASS" \
    -alias tzauto \
    -dname "CN=Auto Time Zone" \
    -keyalg RSA -keysize 2048 -validity 9125
  unset PASS
  echo "Created a local signing key in signing/ (gitignored). Keep it if you want later builds to install over this one."
fi
[[ -f "$KSPROPS" ]] || die "missing $KSPROPS (create it or delete signing/keystore.jks to regenerate)"

STOREPASS="$(read_prop "$KSPROPS" storePassword)"
KEYPASS="$(read_prop "$KSPROPS" keyPassword)"
ALIAS="$(read_prop "$KSPROPS" keyAlias)"
[[ -n "$STOREPASS" && -n "$KEYPASS" && -n "$ALIAS" ]] || die "keystore.properties is missing storePassword, keyPassword, or keyAlias"

"$APKSIGNER" sign --ks "$KS" \
  --ks-pass "pass:${STOREPASS}" \
  --key-pass "pass:${KEYPASS}" \
  --ks-key-alias "$ALIAS" \
  --out "$OUT/tzauto.apk" \
  --v1-signing-enabled true \
  --v2-signing-enabled true \
  "$OUT/aligned.apk"

unset STOREPASS KEYPASS

"$APKSIGNER" verify --verbose "$OUT/tzauto.apk"
ls -lh "$OUT/tzauto.apk"
echo BUILD_OK
