package mk.bst.tzauto;

import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;
import android.util.Log;

public class BootReceiver extends BroadcastReceiver {
    @Override
    public void onReceive(Context context, Intent intent) {
        String action = intent != null ? intent.getAction() : "null";
        if (Intent.ACTION_SHUTDOWN.equals(action) || "android.intent.action.QUICKBOOT_POWEROFF".equals(action)) {
            ClockSync.recordTimeIfValid(context, true);
            Log.i("TzAuto", "event " + action + " (saved clock)");
            return;
        }
        Log.i("TzAuto", "event " + action);
        TzJobService.schedule(context, true);
    }
}
