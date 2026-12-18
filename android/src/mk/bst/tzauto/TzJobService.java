package mk.bst.tzauto;

import android.app.job.JobInfo;
import android.app.job.JobParameters;
import android.app.job.JobScheduler;
import android.app.job.JobService;
import android.content.ComponentName;
import android.app.PendingIntent;
import android.content.Context;
import android.content.Intent;
import android.content.SharedPreferences;
import android.net.ConnectivityManager;
import android.net.LinkProperties;
import android.net.Network;
import android.net.NetworkCapabilities;
import android.net.NetworkRequest;
import android.os.Build;
import android.os.SystemClock;
import java.util.ArrayList;
import java.util.List;
import android.util.Log;
import java.net.InetAddress;
import java.io.BufferedReader;
import java.io.File;
import java.io.FileOutputStream;
import java.io.InputStream;
import java.io.InputStreamReader;

public class TzJobService extends JobService {
    static final int JOB_PERIODIC = 1;
    static final int JOB_ONCE = 2;
    static final int JOB_PORTAL_FOLLOWUP = 3;
    static final int JOB_NET = 4;
    static final int EXIT_PORTAL = 10;
    static final int EXIT_HOTEL = 11; // disconnected or just joined hotel Wi-Fi: look again in ~1 min
    static final int JOB_HOTEL_FOLLOWUP = 6;
    private static final Object LOCK = new Object();
    // One service instance serves all of this app's jobs, which can overlap
    // (e.g. the 1-min watch and the 15-min periodic), so track each job's thread.
    private final java.util.Map<Integer, Thread> workers = new java.util.HashMap<>();

    static final int JOB_WATCH = 5;
    static final String PREFS = "tzauto";

    static void schedule(Context ctx, boolean alsoImmediate) {
        JobScheduler js = ctx.getSystemService(JobScheduler.class);
        ComponentName cn = new ComponentName(ctx, TzJobService.class);
        // No network constraint: a captive-portal network is not "validated",
        // so a network-required job would never run while the portal blocks.
        js.schedule(new JobInfo.Builder(JOB_PERIODIC, cn)
                .setPersisted(true)
                .setPeriodic(15 * 60 * 1000L)
                .build());
        scheduleWatch(ctx);
        armNetWatch(ctx);
        if (alsoImmediate) {
            js.schedule(new JobInfo.Builder(JOB_ONCE, cn)
                    .setPersisted(false)
                    .setMinimumLatency(3 * 1000L)
                    .setOverrideDeadline(30 * 1000L)
                    .build());
        }
    }

    static void scheduleNetCheck(Context ctx) {
        JobScheduler js = ctx.getSystemService(JobScheduler.class);
        js.schedule(new JobInfo.Builder(JOB_NET, new ComponentName(ctx, TzJobService.class))
                .setMinimumLatency(2 * 1000L)
                .setOverrideDeadline(20 * 1000L)
                .build());
    }

    static void schedulePortalFollowup(Context ctx) {
        JobScheduler js = ctx.getSystemService(JobScheduler.class);
        js.schedule(new JobInfo.Builder(JOB_PORTAL_FOLLOWUP, new ComponentName(ctx, TzJobService.class))
                .setMinimumLatency(2 * 60 * 1000L)
                .setOverrideDeadline(4 * 60 * 1000L)
                .build());
    }

    static void scheduleHotelFollowup(Context ctx) {
        JobScheduler js = ctx.getSystemService(JobScheduler.class);
        js.schedule(new JobInfo.Builder(JOB_HOTEL_FOLLOWUP, new ComponentName(ctx, TzJobService.class))
                .setMinimumLatency(60 * 1000L)
                .setOverrideDeadline(90 * 1000L)
                .build());
    }

    /**
     * Cheap Java-only check about once a minute: did the network or its internet
     * status change? This is what notices a Wi-Fi drop quickly (Android has no
     * background broadcast for "network lost"), so hotel Wi-Fi can kick in.
     */
    static void scheduleWatch(Context ctx) {
        JobScheduler js = ctx.getSystemService(JobScheduler.class);
        js.schedule(new JobInfo.Builder(JOB_WATCH, new ComponentName(ctx, TzJobService.class))
                .setMinimumLatency(45 * 1000L)
                .setOverrideDeadline(75 * 1000L)
                .build());
    }

    /** The real (non-VPN) network with internet, preferring the active one. Tailscale is a VPN. */
    static Network primaryNetwork(ConnectivityManager cm) {
        Network active = cm.getActiveNetwork();
        if (active != null) {
            NetworkCapabilities nc = cm.getNetworkCapabilities(active);
            if (nc != null && !nc.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) {
                return active;
            }
        }
        for (Network n : cm.getAllNetworks()) {
            NetworkCapabilities nc = cm.getNetworkCapabilities(n);
            if (nc != null && !nc.hasTransport(NetworkCapabilities.TRANSPORT_VPN)
                    && nc.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)) {
                return n;
            }
        }
        for (Network n : cm.getAllNetworks()) {
            NetworkCapabilities nc = cm.getNetworkCapabilities(n);
            if (nc != null && !nc.hasTransport(NetworkCapabilities.TRANSPORT_VPN)
                    && nc.hasTransport(NetworkCapabilities.TRANSPORT_WIFI)) {
                return n;
            }
        }
        return null;
    }

    /** "yes" / "no" for Android's internet validation of the real network, "" if none. */
    static String validated(Context ctx) {
        if (Build.VERSION.SDK_INT < 23) {
            return "";
        }
        try {
            ConnectivityManager cm = ctx.getSystemService(ConnectivityManager.class);
            Network n = primaryNetwork(cm);
            NetworkCapabilities nc = n != null ? cm.getNetworkCapabilities(n) : null;
            if (nc == null) {
                return "";
            }
            return nc.hasCapability(NetworkCapabilities.NET_CAPABILITY_VALIDATED) ? "yes" : "no";
        } catch (Exception e) {
            return "";
        }
    }

    static String netSignature(Context ctx) {
        if (Build.VERSION.SDK_INT < 23) {
            return "";
        }
        try {
            ConnectivityManager cm = ctx.getSystemService(ConnectivityManager.class);
            Network n = primaryNetwork(cm);
            return (n == null ? "none" : n.toString()) + ":" + validated(ctx);
        } catch (Exception e) {
            return "";
        }
    }

    /**
     * PendingIntent network callbacks are one-shot (the system drops the request
     * once it fires), so only arm one for a state we are waiting to leave: no
     * network -> wake on connect; network without internet -> wake when it is
     * validated (portal signed in / DNS fixed). Rate-limited to avoid any loop.
     */
    static void armNetWatch(Context ctx) {
        if (Build.VERSION.SDK_INT < 23) {
            return;
        }
        try {
            SharedPreferences sp = ctx.getSharedPreferences(PREFS, Context.MODE_PRIVATE);
            long now = System.currentTimeMillis();
            if (now - sp.getLong("lastArm", 0) < 60 * 1000L) {
                return;
            }
            sp.edit().putLong("lastArm", now).apply();
            ConnectivityManager cm = ctx.getSystemService(ConnectivityManager.class);
            int flags = PendingIntent.FLAG_UPDATE_CURRENT;
            if (Build.VERSION.SDK_INT >= 31) {
                flags |= 0x02000000; // FLAG_MUTABLE: system adds the Network extra
            }
            PendingIntent up = PendingIntent.getBroadcast(ctx, 1,
                    new Intent(ctx, NetReceiver.class).setAction("mk.bst.tzauto.NET_UP"), flags);
            PendingIntent ok = PendingIntent.getBroadcast(ctx, 2,
                    new Intent(ctx, NetReceiver.class).setAction("mk.bst.tzauto.NET_VALIDATED"), flags);
            String v = validated(ctx);
            if (v.isEmpty()) {
                cm.registerNetworkCallback(new NetworkRequest.Builder()
                        .addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET).build(), up);
                Log.i("TzAuto", "watching for a network to connect");
            } else if (v.equals("no")) {
                cm.registerNetworkCallback(new NetworkRequest.Builder()
                        .addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
                        .addCapability(NetworkCapabilities.NET_CAPABILITY_VALIDATED).build(), ok);
                Log.i("TzAuto", "watching for internet to come back");
            }
        } catch (Exception e) {
            Log.w("TzAuto", "network callback registration failed", e);
        }
    }

    private String dnsServers() {
        StringBuilder sb = new StringBuilder();
        if (Build.VERSION.SDK_INT < 23) {
            return "";
        }
        try {
            ConnectivityManager cm = getSystemService(ConnectivityManager.class);
            Network n = primaryNetwork(cm);
            LinkProperties lp = n != null ? cm.getLinkProperties(n) : null;
            if (lp != null) {
                for (InetAddress a : lp.getDnsServers()) {
                    String h = a.getHostAddress();
                    int pct = h.indexOf('%');
                    if (pct >= 0) {
                        h = h.substring(0, pct);
                    }
                    if (sb.length() > 0) {
                        sb.append(',');
                    }
                    sb.append(h);
                }
            }
        } catch (Exception e) {
            Log.w("TzAuto", "dns lookup failed", e);
        }
        return sb.toString();
    }

    @Override
    public boolean onStartJob(JobParameters params) {
        Thread t = new Thread(new JobRunner(params), "tzauto-" + params.getJobId());
        synchronized (workers) {
            workers.put(params.getJobId(), t);
        }
        t.start();
        return true;
    }

    private class JobRunner implements Runnable {
        private final JobParameters params;

        JobRunner(JobParameters params) {
            this.params = params;
        }

        public void run() {
            try {
                runJob(params);
            } finally {
                synchronized (workers) {
                    if (workers.get(params.getJobId()) == Thread.currentThread()) {
                        workers.remove(params.getJobId());
                    }
                }
            }
        }
    }

    @Override
    public boolean onStopJob(JobParameters params) {
        Thread t;
        synchronized (workers) {
            t = workers.get(params.getJobId());
        }
        if (t != null) {
            t.interrupt();
        }
        return true;
    }

    private void runJob(JobParameters currentParams) {
        int code = 1;
        int id = currentParams.getJobId();
        SharedPreferences sp = getSharedPreferences(PREFS, Context.MODE_PRIVATE);
        try {
            if (id == JOB_WATCH) {
                String sig = netSignature(this);
                if (sig.equals(sp.getString("lastSig", ""))) {
                    code = 0;
                    return;
                }
                Log.i("TzAuto", "network changed: " + sp.getString("lastSig", "") + " -> " + sig);
            }
            synchronized (LOCK) {
                code = runHelper(id);
                sp.edit().putString("lastSig", netSignature(this)).apply();
            }
            if (code == EXIT_PORTAL) {
                schedulePortalFollowup(this);
            } else if (code == EXIT_HOTEL) {
                scheduleHotelFollowup(this);
            }
            armNetWatch(this);
            if (id != JOB_WATCH && getSystemService(JobScheduler.class).getPendingJob(JOB_WATCH) == null) {
                scheduleWatch(this); // keep the watch chain alive
            }
        } catch (Exception e) {
            Log.e("TzAuto", "helper failed", e);
        } finally {
            jobFinished(currentParams, id != JOB_WATCH && code != 0 && code != EXIT_PORTAL && code != EXIT_HOTEL);
            if (id == JOB_WATCH) {
                scheduleWatch(this); // after finishing, so it doesn't cancel itself
            }
        }
    }

    private int runHelper(int jobId) throws Exception {
        File dir = getFilesDir();
        File bin = new File(getApplicationInfo().nativeLibraryDir, "libtzauto.so");
        File key = new File(dir, "adbkey");
        File pub = new File(dir, "adbkey.pub");
        extractAsset("adbkey", key, false);
        extractAsset("adbkey.pub", pub, false);
        if (!bin.exists()) {
            throw new java.io.FileNotFoundException("missing " + bin.getAbsolutePath());
        }

        ClockSync.recordTimeIfValid(this, false);
        long floorMs = ClockSync.floorTimeMs(this);
        long nowMs = System.currentTimeMillis();
        long elapsedMs = SystemClock.elapsedRealtime();
        String val = validated(this);
        Network net = null;
        if (Build.VERSION.SDK_INT >= 23) {
            try {
                ConnectivityManager cm = getSystemService(ConnectivityManager.class);
                if (cm != null) {
                    net = primaryNetwork(cm);
                }
            } catch (Exception ignored) {
            }
        }

        // Fetch time directly on the Wi-Fi network (even when unvalidated) on boot,
        // network change, unvalidated Wi-Fi, RUN_NOW, or whenever the clock is behind floor.
        ClockSync.NetTime nt = null;
        boolean shouldCheckNet = (net != null) && (nowMs < floorMs || !"yes".equals(val)
                || jobId == JOB_ONCE || jobId == JOB_NET);
        if (shouldCheckNet) {
            nt = ClockSync.fetchNetworkTime(net, floorMs);
            if (nt != null) {
                Log.i("TzAuto", "clock: fetched network time via " + nt.source + " (" + nt.unixMs + ")");
            } else {
                Log.i("TzAuto", "clock: network time fetch unavailable (using floor " + floorMs + ")");
            }
        }

        List<String> cmd = new ArrayList<>();
        cmd.add(bin.getAbsolutePath());
        cmd.add("--mode");
        cmd.add("job");
        cmd.add("--key");
        cmd.add(key.getAbsolutePath());
        cmd.add("--dns");
        cmd.add(dnsServers());
        cmd.add("--validated");
        cmd.add(val);
        cmd.add("--floor-time");
        cmd.add(Long.toString(floorMs));
        cmd.add("--elapsed");
        cmd.add(Long.toString(elapsedMs));
        if (nt != null) {
            cmd.add("--net-time");
            cmd.add(Long.toString(nt.unixMs));
            cmd.add("--net-time-elapsed");
            cmd.add(Long.toString(nt.elapsedMs));
            cmd.add("--net-time-source");
            cmd.add(nt.source);
        }

        ProcessBuilder pb = new ProcessBuilder(cmd);
        pb.redirectErrorStream(true);
        pb.directory(dir);
        Process p = pb.start();
        BufferedReader r = new BufferedReader(new InputStreamReader(p.getInputStream()));
        String line;
        while ((line = r.readLine()) != null) {
            Log.i("TzAuto", line);
        }
        int code = p.waitFor();
        Log.i("TzAuto", "helper exit " + code);

        // Java-side fallback if clock was badly wrong and still wrong (e.g. local ADB unauthorized).
        long targetMs = nt != null ? nt.unixMs : (nowMs < floorMs ? floorMs : 0L);
        if (targetMs > 0L) {
            long afterMs = System.currentTimeMillis();
            boolean stillWrong = nt != null
                    ? Math.abs(afterMs - nt.unixMs) > 120_000L
                    : afterMs < floorMs;
            if (stillWrong) {
                ClockSync.toggleAutoTimeJava(this);
            }
            if (!"yes".equals(val) && net != null) {
                ClockSync.reportConnectivity(this, net);
            }
        }
        ClockSync.recordTimeIfValid(this, false);
        return code;
    }

    private void extractAsset(String name, File dest, boolean exec) throws Exception {
        InputStream in = getAssets().open(name);
        try {
            FileOutputStream out = new FileOutputStream(dest);
            try {
                byte[] buf = new byte[8192];
                int n;
                while ((n = in.read(buf)) > 0) {
                    out.write(buf, 0, n);
                }
            } finally {
                out.close();
            }
        } finally {
            in.close();
        }
        dest.setReadable(true, true);
        dest.setWritable(true, true);
        if (exec) {
            dest.setExecutable(true, true);
        }
    }
}
