package mk.bst.tzauto;

import android.app.job.JobInfo;
import android.app.job.JobParameters;
import android.app.job.JobScheduler;
import android.app.job.JobService;
import android.content.ComponentName;
import android.content.Context;
import android.util.Log;
import java.io.BufferedReader;
import java.io.File;
import java.io.FileOutputStream;
import java.io.InputStream;
import java.io.InputStreamReader;

public class TzJobService extends JobService {
    static final int JOB_PERIODIC = 1;
    static final int JOB_ONCE = 2;
    private Thread worker;
    private JobParameters currentParams;

    static void schedule(Context ctx, boolean alsoImmediate) {
        JobScheduler js = ctx.getSystemService(JobScheduler.class);
        ComponentName cn = new ComponentName(ctx, TzJobService.class);
        js.schedule(new JobInfo.Builder(JOB_PERIODIC, cn)
                .setPersisted(true)
                .setRequiredNetworkType(JobInfo.NETWORK_TYPE_ANY)
                .setPeriodic(15 * 60 * 1000L)
                .build());
        if (alsoImmediate) {
            js.schedule(new JobInfo.Builder(JOB_ONCE, cn)
                    .setPersisted(false)
                    .setRequiredNetworkType(JobInfo.NETWORK_TYPE_ANY)
                    .setMinimumLatency(3 * 1000L)
                    .setOverrideDeadline(30 * 1000L)
                    .build());
        }
    }

    @Override
    public boolean onStartJob(JobParameters params) {
        currentParams = params;
        worker = new Thread(new JobRunner(), "tzauto");
        worker.start();
        return true;
    }

    private class JobRunner implements Runnable {
        public void run() {
            runJob();
        }
    }

    @Override
    public boolean onStopJob(JobParameters params) {
        if (worker != null) {
            worker.interrupt();
        }
        return true;
    }

    private void runJob() {
        int code = 1;
        try {
            code = runHelper();
        } catch (Exception e) {
            Log.e("TzAuto", "helper failed", e);
        } finally {
            jobFinished(currentParams, code != 0);
        }
    }

    private int runHelper() throws Exception {
        File dir = getFilesDir();
        File bin = new File(getApplicationInfo().nativeLibraryDir, "libtzauto.so");
        File key = new File(dir, "adbkey");
        File pub = new File(dir, "adbkey.pub");
        extractAsset("adbkey", key, false);
        extractAsset("adbkey.pub", pub, false);
        if (!bin.exists()) {
            throw new java.io.FileNotFoundException("missing " + bin.getAbsolutePath());
        }
        ProcessBuilder pb = new ProcessBuilder(bin.getAbsolutePath(), "--key", key.getAbsolutePath());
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
