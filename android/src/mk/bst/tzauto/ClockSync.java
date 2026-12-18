package mk.bst.tzauto;

import android.content.Context;
import android.content.SharedPreferences;
import android.net.ConnectivityManager;
import android.net.Network;
import android.os.Build;
import android.os.SystemClock;
import android.provider.Settings;
import android.util.Log;
import java.net.DatagramPacket;
import java.net.DatagramSocket;
import java.net.HttpURLConnection;
import java.net.InetAddress;
import java.net.URL;

/**
 * Fetches current time bound directly to a specific Network (even when Android
 * marks it unvalidated and the default network is null), and persists the last
 * known good timestamp for offline boot-time clock recovery.
 */
final class ClockSync {
    private static final String TAG = "TzAuto";
    private static final String KEY_LAST_GOOD_TIME = "lastGoodTimeMs";
    private static final long NTP_EPOCH_OFFSET_SEC = 2208988800L;
    private static final long MAX_SANE_UNIX_MS = 4102444800000L; // 2100-01-01T00:00:00Z
    private static final int NTP_TIMEOUT_MS = 2500;
    private static final int HTTP_TIMEOUT_MS = 3000;

    private static final String[] NTP_HOSTS = {
        "time.android.com",
        "time.google.com",
        "pool.ntp.org",
        "216.239.35.0",
        "216.239.35.4",
        "216.239.35.8"
    };

    private static final String[] HTTP_URLS = {
        "http://connectivitycheck.gstatic.com/generate_204",
        "http://neverssl.com/",
        "http://www.google.com/gen_204"
    };

    static final class NetTime {
        final long unixMs;
        final long elapsedMs;
        final String source;

        NetTime(long unixMs, long elapsedMs, String source) {
            this.unixMs = unixMs;
            this.elapsedMs = elapsedMs;
            this.source = source;
        }
    }

    private static SharedPreferences prefs(Context ctx) {
        Context storage = ctx;
        if (Build.VERSION.SDK_INT >= 24) {
            storage = ctx.createDeviceProtectedStorageContext();
        }
        return storage.getSharedPreferences(TzJobService.PREFS, Context.MODE_PRIVATE);
    }

    static long floorTimeMs(Context ctx) {
        long saved = 0L;
        try {
            saved = prefs(ctx).getLong(KEY_LAST_GOOD_TIME, 0L);
        } catch (Exception ignored) {
        }
        return Math.max(BuildInfo.BUILD_TIME_MS, saved);
    }

    static void recordTimeIfValid(Context ctx, boolean syncCommit) {
        long now = System.currentTimeMillis();
        long floor = floorTimeMs(ctx);
        if (now >= floor && now < MAX_SANE_UNIX_MS) {
            try {
                SharedPreferences.Editor ed = prefs(ctx).edit().putLong(KEY_LAST_GOOD_TIME, now);
                if (syncCommit) {
                    ed.commit();
                } else {
                    ed.apply();
                }
            } catch (Exception ignored) {
            }
        }
    }

    /**
     * Try NTP over UDP (bound via Network.bindSocket) and plain HTTP Date header
     * (via Network.openConnection) on the given network, without needing Android
     * to have validated internet.
     */
    static NetTime fetchNetworkTime(Network net, long minValidMs) {
        if (net == null) {
            return null;
        }
        long saneMin = Math.max(BuildInfo.BUILD_TIME_MS - 86400_000L, minValidMs - 86400_000L);

        // 1) Plain HTTP Date header via Network.openConnection (fast, works even when UDP/123 is blocked)
        for (String u : HTTP_URLS) {
            NetTime nt = fetchHttpDate(net, u, saneMin);
            if (nt != null) {
                return nt;
            }
        }

        // 2) NTP over UDP via Network.bindSocket (works even if HTTP is intercepted)
        for (String host : NTP_HOSTS) {
            NetTime nt = fetchNtp(net, host, saneMin);
            if (nt != null) {
                return nt;
            }
        }
        return null;
    }

    private static NetTime fetchHttpDate(Network net, String urlStr, long saneMin) {
        // Try bound to the specific Wi-Fi network first (works even when unvalidated
        // and default network is null). If a VPN blocks binding to the underlying
        // network (EPERM), fall back to an unbound connection.
        if (net != null && Build.VERSION.SDK_INT >= 23) {
            NetTime bound = fetchHttpDateOnce(net, urlStr, saneMin);
            if (bound != null) {
                return bound;
            }
        }
        return fetchHttpDateOnce(null, urlStr, saneMin);
    }

    private static NetTime fetchHttpDateOnce(Network net, String urlStr, long saneMin) {
        HttpURLConnection conn = null;
        try {
            URL url = new URL(urlStr);
            if (net != null && Build.VERSION.SDK_INT >= 23) {
                conn = (HttpURLConnection) net.openConnection(url);
            } else {
                conn = (HttpURLConnection) url.openConnection();
            }
            conn.setRequestMethod("HEAD");
            conn.setInstanceFollowRedirects(false);
            conn.setUseCaches(false);
            conn.setConnectTimeout(HTTP_TIMEOUT_MS);
            conn.setReadTimeout(HTTP_TIMEOUT_MS);
            conn.setRequestProperty("User-Agent", "TravelStickTZ/1.5");
            conn.connect();
            long dateMs = conn.getDate();
            long elapsed = SystemClock.elapsedRealtime();
            if (dateMs >= saneMin && dateMs < MAX_SANE_UNIX_MS) {
                return new NetTime(dateMs, elapsed, "http:" + url.getHost());
            }
        } catch (Exception e) {
            Log.d(TAG, "clock http(" + (net != null ? "bound" : "default") + ") " + urlStr + " failed: " + e.getMessage());
        } finally {
            if (conn != null) {
                conn.disconnect();
            }
        }
        return null;
    }

    private static NetTime fetchNtp(Network net, String host, long saneMin) {
        if (net != null && Build.VERSION.SDK_INT >= 23) {
            NetTime bound = fetchNtpOnce(net, host, saneMin);
            if (bound != null) {
                return bound;
            }
        }
        return fetchNtpOnce(null, host, saneMin);
    }

    private static NetTime fetchNtpOnce(Network net, String host, long saneMin) {
        DatagramSocket sock = null;
        try {
            InetAddress addr = (net != null && Build.VERSION.SDK_INT >= 23)
                    ? net.getByName(host)
                    : InetAddress.getByName(host);
            sock = new DatagramSocket();
            sock.setSoTimeout(NTP_TIMEOUT_MS);
            if (net != null && Build.VERSION.SDK_INT >= 23) {
                net.bindSocket(sock);
            }
            byte[] buf = new byte[48];
            buf[0] = 0x1b; // LI=0, VN=3, Mode=3 (client)
            DatagramPacket req = new DatagramPacket(buf, buf.length, addr, 123);
            sock.send(req);
            DatagramPacket resp = new DatagramPacket(buf, buf.length);
            sock.receive(resp);
            long elapsed = SystemClock.elapsedRealtime();
            if (resp.getLength() < 48) {
                return null;
            }
            long sec = readUint32(buf, 40);
            long frac = readUint32(buf, 44);
            if (sec < NTP_EPOCH_OFFSET_SEC) {
                return null;
            }
            long unixMs = (sec - NTP_EPOCH_OFFSET_SEC) * 1000L + (frac * 1000L) / 0x100000000L;
            if (unixMs >= saneMin && unixMs < MAX_SANE_UNIX_MS) {
                return new NetTime(unixMs, elapsed, "ntp:" + host);
            }
        } catch (Exception e) {
            Log.d(TAG, "clock ntp(" + (net != null ? "bound" : "default") + ") " + host + " failed: " + e.getMessage());
        } finally {
            if (sock != null) {
                sock.close();
            }
        }
        return null;
    }

    private static long readUint32(byte[] b, int off) {
        return ((long) (b[off] & 0xff) << 24)
                | ((long) (b[off + 1] & 0xff) << 16)
                | ((long) (b[off + 2] & 0xff) << 8)
                | ((long) (b[off + 3] & 0xff));
    }

    /** Fallback when local ADB isn't available: toggle Settings.Global.AUTO_TIME via WRITE_SECURE_SETTINGS. */
    static boolean toggleAutoTimeJava(Context ctx) {
        try {
            Settings.Global.putInt(ctx.getContentResolver(), Settings.Global.AUTO_TIME, 0);
            try {
                Thread.sleep(800);
            } catch (InterruptedException ignored) {
                Thread.currentThread().interrupt();
            }
            Settings.Global.putInt(ctx.getContentResolver(), Settings.Global.AUTO_TIME, 1);
            Log.i(TAG, "clock: toggled Settings.Global.auto_time 0->1 via WRITE_SECURE_SETTINGS");
            return true;
        } catch (SecurityException se) {
            Log.w(TAG, "clock: WRITE_SECURE_SETTINGS not granted; cannot toggle auto_time from Java");
            return false;
        } catch (Exception e) {
            Log.w(TAG, "clock: Java auto_time toggle failed: " + e.getMessage());
            return false;
        }
    }

    /** Nudge Android's ConnectivityService to re-validate an unvalidated network without dropping Wi-Fi. */
    static void reportConnectivity(Context ctx, Network net) {
        if (Build.VERSION.SDK_INT < 23 || net == null) {
            return;
        }
        try {
            ConnectivityManager cm = ctx.getSystemService(ConnectivityManager.class);
            if (cm != null) {
                cm.reportNetworkConnectivity(net, true);
                Log.i(TAG, "clock: nudged ConnectivityManager to re-validate network");
            }
        } catch (Exception e) {
            Log.d(TAG, "clock: reportNetworkConnectivity failed: " + e.getMessage());
        }
    }
}
