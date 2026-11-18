package mk.bst.tzauto;

import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;
import android.util.Log;

public class RunNowReceiver extends BroadcastReceiver {
    @Override
    public void onReceive(Context context, Intent intent) {
        Log.i("TzAuto", "RUN_NOW");
        TzJobService.schedule(context, true);
    }
}
