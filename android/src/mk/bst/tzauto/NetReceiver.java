package mk.bst.tzauto;

import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;
import android.util.Log;

/** Fired by ConnectivityManager when a network connects or becomes validated. */
public class NetReceiver extends BroadcastReceiver {
    @Override
    public void onReceive(Context context, Intent intent) {
        Log.i("TzAuto", "network event " + (intent != null ? intent.getAction() : "null"));
        TzJobService.scheduleNetCheck(context);
    }
}
