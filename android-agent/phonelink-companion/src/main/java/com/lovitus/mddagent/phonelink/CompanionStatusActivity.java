package com.lovitus.mddagent.phonelink;

import android.app.Activity;
import android.os.Bundle;
import android.os.IBinder;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.TextView;

/**
 * Minimal local-only status &amp; ADB activation instructions screen for {@code :phonelink-companion}.
 * Contains ZERO network UI, ZERO login forms, and ZERO gateway credentials.
 */
public final class CompanionStatusActivity extends Activity {
    private TextView statusView;

    @Override
    protected void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);
        int pad = Math.round(20 * getResources().getDisplayMetrics().density);
        LinearLayout box = new LinearLayout(this);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(pad, pad, pad, pad);

        TextView title = new TextView(this);
        title.setText(R.string.companion_title);
        title.setTextSize(20f);
        box.addView(title);

        TextView sub = new TextView(this);
        sub.setText(R.string.companion_subtitle);
        sub.setPadding(0, pad / 2, 0, pad);
        box.addView(sub);

        statusView = new TextView(this);
        statusView.setTextSize(15f);
        box.addView(statusView);

        TextView adb = new TextView(this);
        adb.setText(getString(R.string.companion_adb_hint, getPackageName()));
        adb.setTextIsSelectable(true);
        adb.setPadding(0, pad, 0, 0);
        box.addView(adb);

        ScrollView scroll = new ScrollView(this);
        scroll.addView(box);
        setContentView(scroll);
    }

    @Override
    protected void onResume() {
        super.onResume();
        IBinder cur = BridgeProvider.privilegedBinder;
        boolean activated = cur != null && cur.isBinderAlive();
        statusView.setText(activated ? R.string.companion_status_activated : R.string.companion_status_not_activated);
    }
}
