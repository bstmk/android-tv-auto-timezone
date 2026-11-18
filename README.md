# Auto Time Zone for Android TV

A small, headless app that sets the time zone on Android TV and streaming sticks from your public IP.

On many sticks, automatic time zone is missing or broken. You travel, the clock stays on the old zone, and the only fix is a trip through Settings. This app does that for you. It has no UI and no notifications.

Package name: `mk.bst.tzauto`

## How it works

At boot, and about every 15 minutes after that, the app:

1. Looks up the time zone for your current public IP (via [ip-api.com](https://ip-api.com), with a fallback).
2. If the device is already on that zone, it does nothing.
3. If not, it sets the zone through local ADB at `127.0.0.1:5555` (`cmd alarm set-timezone`).

Network debugging has to stay enabled so ADB is listening on that port. The app only talks to localhost; it does not open your stick to the network by itself.

## Requirements

- An Android TV or streaming stick
- Developer options, with **USB debugging** and **network debugging** (ADB over TCP on port 5555) turned on
- The app's ADB key authorized on the device (see below)
- Internet access for the lookup

## Build

You need:

- [Go](https://go.dev/dl/) 1.22 or newer
- A JDK 11 or newer (`javac` and `keytool` on your PATH, or `JAVA_HOME` set)
- The [Android SDK](https://developer.android.com/studio) with platform 34 and build-tools (`aapt2`, `d8`, `zipalign`, `apksigner`)

```bash
export ANDROID_HOME="$HOME/Library/Android/sdk"   # or your SDK path
./build.sh
```

The APK is written to `out/tzauto.apk`. The script builds both `armeabi-v7a` and `arm64-v8a`.

You can also put the SDK path in a gitignored `local.properties` file:

```
sdk.dir=/path/to/Android/sdk
```

On the first build, the script generates two gitignored things:

- `keys/adbkey` and `keys/adbkey.pub` — the ADB key the app uses to talk to the local `adbd`. **Do not commit these.**
- `signing/keystore.jks` and `signing/keystore.properties` — a local signing key. Keep this folder if you want later builds to install over the same app.

## Install

Connect with ADB (USB or network), then install:

```bash
adb connect STICK_IP:5555
adb install -r out/tzauto.apk
```

### Turn on network debugging

On the TV or stick:

1. Enable Developer options (Settings → About, click Build number seven times).
2. Turn on **USB debugging**.
3. Turn on **Network debugging**, **ADB over network**, or the option that listens on TCP port **5555**. The exact name varies by firmware.
4. Accept the “Allow debugging?” prompt on the TV.

The app talks to `127.0.0.1:5555`. A “wireless debugging” mode that uses a random port will not work unless port 5555 is also open. Network debugging has to stay on after reboot, or the app cannot change the zone.

### Authorize the app’s ADB key

The app is an ADB client. Its key has to be allowed, just like a computer’s key.

The built APK embeds that private key, so **do not share your built APK**. Anyone with it could use the key if they can also reach ADB on the stick. Build your own, and do not expose ADB past localhost.

**If `adb shell` is root** (common on some sticks), append the public key and restart `adbd`:

```bash
adb push keys/adbkey.pub /data/local/tmp/tzauto.pub
adb shell "cat /data/local/tmp/tzauto.pub >> /data/misc/adb/adb_keys; chown system:shell /data/misc/adb/adb_keys"
# then reconnect, or: adb shell start adbd  (after stop), depending on the device
```

**Without root**, temporarily use the app’s key from your computer, accept the on-screen prompt, then switch back to your usual key:

```bash
# 1. Stop adb and move your usual keys aside
adb kill-server
mv ~/.android/adbkey ~/.android/adbkey.backup
mv ~/.android/adbkey.pub ~/.android/adbkey.pub.backup

# 2. Use the app's key, connect, and accept the prompt on the TV
cp keys/adbkey ~/.android/adbkey
cp keys/adbkey.pub ~/.android/adbkey.pub
adb connect STICK_IP:5555
adb shell echo ok

# 3. Restore your usual keys
adb kill-server
mv ~/.android/adbkey.backup ~/.android/adbkey
mv ~/.android/adbkey.pub.backup ~/.android/adbkey.pub
```

After that, both keys should stay authorized on the stick.

## Verify

```bash
# Current zone
adb shell getprop persist.sys.timezone

# App logs
adb logcat -s TzAuto:I

# Run once now
adb shell am broadcast -a mk.bst.tzauto.RUN_NOW -n mk.bst.tzauto/.RunNowReceiver
```

To test a correction, set a wrong zone and trigger a run:

```bash
adb shell cmd alarm set-timezone America/Los_Angeles
adb shell am broadcast -a mk.bst.tzauto.RUN_NOW -n mk.bst.tzauto/.RunNowReceiver
adb logcat -s TzAuto:I
adb shell getprop persist.sys.timezone
```

You should see the zone return to the one for your public IP.

## Limitations

- If the stick uses a VPN or a Tailscale **exit node**, the lookup sees the exit node’s IP, so the app will set *that* time zone, not the one for your real location. Use the exit node only when you want that.
- Network debugging must stay enabled. If you turn it off, the app cannot change the zone (unless the firmware allows `cmd alarm set-timezone` without ADB, which most TVs do not).
- The app sets the time zone only, not the clock. Android still needs a working network time source.
- First-generation “wireless debugging” (random port) is not enough; ADB has to listen on port 5555.

## Privacy

The app asks [ip-api.com](https://ip-api.com) for the time zone of your public IP. The request uses HTTP (the free ip-api endpoint; this is why the app allows cleartext traffic) and asks only for `status`, `message`, and `timezone`. If that fails, it falls back to [worldtimeapi.org](https://worldtimeapi.org/api/ip). No account, device name, or other personal data is sent. Those services will see your public IP — that is how they choose a time zone.

## License

[MIT](LICENSE). Copyright © 2026 BoBaN.
