package mk.bst.tzauto;

import android.app.Activity;
import android.os.Bundle;
import android.util.Log;

// Minimal entry point so the app can be launched once after a sideload
// install (Android keeps never-launched apps in the stopped state, which
// blocks its boot receiver and jobs). It schedules the jobs and exits.
public class MainActivity extends Activity {
    @Override
    protected void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);
        Log.i("TzAuto", "launched via MainActivity: scheduling jobs");
        TzJobService.schedule(this, true);
        finish();
    }
}
