package com.lovitus.mddagent;

import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.content.ServiceConnection;
import android.os.Build;
import android.os.IBinder;
import android.service.quicksettings.Tile;
import android.service.quicksettings.TileService;

/**
 * Quick Settings tile toggling Agent availability while respecting active-call
 * and eUICC write busy guards.
 */
public final class AgentTileService extends TileService {
    public static final class TileSpec {
        public final int tileState;
        public final int subtitleRes;
        public final boolean toggleBlocked;

        public TileSpec(int tileState, int subtitleRes, boolean toggleBlocked) {
            this.tileState = tileState;
            this.subtitleRes = subtitleRes;
            this.toggleBlocked = toggleBlocked;
        }
    }

    public static TileSpec computeTileSpec(boolean available, boolean callBusy, boolean euiccWriteBusy) {
        if (euiccWriteBusy) {
            return new TileSpec(Tile.STATE_UNAVAILABLE, R.string.tile_busy_esim, true);
        }
        if (callBusy) {
            return new TileSpec(Tile.STATE_UNAVAILABLE, R.string.tile_busy_call, true);
        }
        if (available) {
            return new TileSpec(Tile.STATE_ACTIVE, R.string.tile_active_subtitle, false);
        }
        return new TileSpec(Tile.STATE_INACTIVE, R.string.tile_inactive_subtitle, false);
    }

    private AgentService service;
    private boolean bound;
    private final Runnable serviceListener = this::refreshTile;

    private final ServiceConnection connection = new ServiceConnection() {
        @Override
        public void onServiceConnected(ComponentName name, IBinder binder) {
            if (binder instanceof AgentService.LocalBinder) {
                service = ((AgentService.LocalBinder) binder).service();
                if (service != null) {
                    service.addListener(serviceListener);
                }
                refreshTile();
            }
        }

        @Override
        public void onServiceDisconnected(ComponentName name) {
            if (service != null) {
                service.removeListener(serviceListener);
            }
            service = null;
            refreshTile();
        }
    };

    @Override
    public void onStartListening() {
        super.onStartListening();
        if (!bound) {
            try {
                bound = bindService(new Intent(this, AgentService.class), connection, 0);
            } catch (RuntimeException ignored) {
                bound = false;
            }
        }
        refreshTile();
    }

    @Override
    public void onStopListening() {
        if (service != null) {
            service.removeListener(serviceListener);
            service = null;
        }
        if (bound) {
            bound = false;
            try {
                unbindService(connection);
            } catch (IllegalArgumentException ignored) {
            }
        }
        super.onStopListening();
    }

    @Override
    public void onClick() {
        super.onClick();
        AgentService current = service;
        boolean available = current != null && current.available();
        boolean callBusy = current != null && current.isCallBusyForTile();
        boolean euiccBusy = current != null && current.isEuiccBusyForTile();
        TileSpec spec = computeTileSpec(available, callBusy, euiccBusy);
        if (spec.toggleBlocked) {
            refreshTile();
            return;
        }
        if (available && current != null) {
            current.pause();
        } else {
            try {
                startForegroundService(new Intent(this, AgentService.class).setAction(AgentService.START));
            } catch (RuntimeException ignored) {
            }
        }
        refreshTile();
    }

    private void refreshTile() {
        Tile tile = getQsTile();
        if (tile == null) return;
        AgentService current = service;
        boolean available = current != null && current.available();
        boolean callBusy = current != null && current.isCallBusyForTile();
        boolean euiccBusy = current != null && current.isEuiccBusyForTile();
        TileSpec spec = computeTileSpec(available, callBusy, euiccBusy);
        tile.setState(spec.tileState);
        tile.setLabel(getString(R.string.tile_availability_label));
        if (Build.VERSION.SDK_INT >= 29) {
            tile.setSubtitle(getString(spec.subtitleRes));
        }
        tile.updateTile();
    }

    static void requestRefresh(Context context) {
        if (context == null) return;
        try {
            TileService.requestListeningState(
                context.getApplicationContext(),
                new ComponentName(context.getApplicationContext(), AgentTileService.class)
            );
        } catch (Throwable ignored) {
        }
    }
}
