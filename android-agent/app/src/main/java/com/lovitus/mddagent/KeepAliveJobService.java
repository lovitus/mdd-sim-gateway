package com.lovitus.mddagent;

import android.app.job.JobInfo;
import android.app.job.JobParameters;
import android.app.job.JobScheduler;
import android.app.job.JobService;
import android.content.ComponentName;
import android.content.Context;
import android.content.Intent;
import android.os.Build;

import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;

/**
 * Persisted periodic (15-minute) and short-delay recovery JobService that resurrects
 * {@link AgentService} if the OS/ROM kills it in the background while gateway availability or
 * local VoWiFi keepalive is still desired.
 *
 * <p>Cancelled whenever the user explicitly pauses/signs out and local VoWiFi is not desired.
 */
public final class KeepAliveJobService extends JobService {
    public static final int JOB_ID_PERIODIC = 41001;
    public static final int JOB_ID_QUICK_RECOVERY = 41002;
    public static final long PERIODIC_INTERVAL_MS = 15L * 60L * 1000L;
    public static final long QUICK_RECOVERY_DELAY_MS = 3_000L;

    private static final ExecutorService JOB_EXECUTOR = Executors.newSingleThreadExecutor(r -> {
        Thread t = new Thread(r, "mdd-keepalive-job");
        t.setDaemon(true);
        return t;
    });

    interface SchedulerBackend {
        boolean hasPendingJob(int jobId);
        boolean schedulePeriodic(int jobId, long intervalMs, boolean persisted);
        boolean scheduleOneShot(int jobId, long minLatencyMs, long maxDelayMs);
        void cancel(int jobId);
    }

    /**
     * Synchronizes the 15-minute persisted periodic keepalive job with desired runtime intent.
     * Safe to call repeatedly: avoids resetting an already-pending periodic schedule.
     */
    public static void syncSchedule(Context context, boolean shouldKeepAlive) {
        if (context == null) return;
        Context appCtx = context.getApplicationContext();
        if (appCtx == null) appCtx = context;
        JobScheduler js = appCtx.getSystemService(JobScheduler.class);
        if (js == null) return;
        ComponentName component = new ComponentName(appCtx, KeepAliveJobService.class);
        syncScheduleWithBackend(new AndroidSchedulerBackend(js, component), shouldKeepAlive);
    }

    static void syncScheduleWithBackend(SchedulerBackend backend, boolean shouldKeepAlive) {
        if (backend == null) return;
        if (shouldKeepAlive) {
            if (!backend.hasPendingJob(JOB_ID_PERIODIC)) {
                backend.schedulePeriodic(JOB_ID_PERIODIC, PERIODIC_INTERVAL_MS, true);
            }
        } else {
            backend.cancel(JOB_ID_PERIODIC);
            backend.cancel(JOB_ID_QUICK_RECOVERY);
        }
    }

    /**
     * Schedules a short-delay one-shot self-check (used from {@link AgentService#onTaskRemoved})
     * when the app is swiped from Recents while gateway availability or local VoWiFi is active.
     */
    public static void scheduleQuickRecovery(Context context, long delayMs) {
        if (context == null) return;
        Context appCtx = context.getApplicationContext();
        if (appCtx == null) appCtx = context;
        JobScheduler js = appCtx.getSystemService(JobScheduler.class);
        if (js == null) return;
        ComponentName component = new ComponentName(appCtx, KeepAliveJobService.class);
        long safeDelay = Math.max(1_000L, delayMs);
        new AndroidSchedulerBackend(js, component)
            .scheduleOneShot(JOB_ID_QUICK_RECOVERY, safeDelay, safeDelay + 10_000L);
    }

    private static final long DOZE_RECOVERY_GRACE_MS = 5_000L;
    private final java.util.Set<Integer> stoppedJobIds = java.util.concurrent.ConcurrentHashMap.newKeySet();

    @Override
    public boolean onStartJob(final JobParameters params) {
        final Context appCtx = getApplicationContext() != null ? getApplicationContext() : this;
        final int jobId = params == null ? -1 : params.getJobId();
        stoppedJobIds.remove(jobId);
        try {
            JOB_EXECUTOR.execute(() -> {
                try {
                    if (AgentService.isServiceRunning()) {
                        boolean recoveryNudged = AgentService.onKeepAliveTick();
                        if (recoveryNudged && !stoppedJobIds.contains(jobId)) {
                            // Keep JobScheduler's OS Doze maintenance window alive briefly so
                            // HTTPS session renewal / WebSocket reconnect can finish before CPU sleep.
                            long deadline = android.os.SystemClock.elapsedRealtime() + DOZE_RECOVERY_GRACE_MS;
                            while (!stoppedJobIds.contains(jobId) && AgentService.isServiceRunning()
                                    && android.os.SystemClock.elapsedRealtime() < deadline) {
                                AgentService svc = AgentService.activeInstance;
                                if (svc == null || !svc.isRecoveryInProgress()) break;
                                try {
                                    Thread.sleep(250L);
                                } catch (InterruptedException ignored) {
                                    Thread.currentThread().interrupt();
                                    break;
                                }
                            }
                        }
                        return;
                    }
                    String action = BootReceiver.resolvePersistedRestoreAction(appCtx);
                    if (action == null) {
                        // Persisted intent is paused/logged out -> cancel periodic job cleanly.
                        syncSchedule(appCtx, false);
                        return;
                    }
                    try {
                        appCtx.startForegroundService(new Intent(appCtx, AgentService.class).setAction(action));
                    } catch (RuntimeException ignored) {
                        // Gracefully absorb ForegroundServiceStartNotAllowedException / SecurityException.
                    }
                } finally {
                    stoppedJobIds.remove(jobId);
                    jobFinished(params, false);
                }
            });
            return true;
        } catch (RuntimeException rejected) {
            stoppedJobIds.remove(jobId);
            return false;
        }
    }

    @Override
    public boolean onStopJob(JobParameters params) {
        if (params != null) stoppedJobIds.add(params.getJobId());
        return false;
    }

    private static final class AndroidSchedulerBackend implements SchedulerBackend {
        private final JobScheduler js;
        private final ComponentName component;

        AndroidSchedulerBackend(JobScheduler js, ComponentName component) {
            this.js = js;
            this.component = component;
        }

        @Override
        public boolean hasPendingJob(int jobId) {
            try {
                return js.getPendingJob(jobId) != null;
            } catch (RuntimeException ignored) {
                return false;
            }
        }

        @Override
        public boolean schedulePeriodic(int jobId, long intervalMs, boolean persisted) {
            try {
                JobInfo.Builder b = new JobInfo.Builder(jobId, component)
                    .setPeriodic(Math.max(JobInfo.getMinPeriodMillis(), intervalMs))
                    .setPersisted(persisted);
                return js.schedule(b.build()) == JobScheduler.RESULT_SUCCESS;
            } catch (RuntimeException ignored) {
                return false;
            }
        }

        @Override
        public boolean scheduleOneShot(int jobId, long minLatencyMs, long maxDelayMs) {
            try {
                JobInfo.Builder b = new JobInfo.Builder(jobId, component)
                    .setMinimumLatency(minLatencyMs)
                    .setOverrideDeadline(Math.max(minLatencyMs + 1_000L, maxDelayMs));
                if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
                    // Standard non-expedited short latency job works reliably without FGS quota faults.
                }
                return js.schedule(b.build()) == JobScheduler.RESULT_SUCCESS;
            } catch (RuntimeException ignored) {
                return false;
            }
        }

        @Override
        public void cancel(int jobId) {
            try {
                js.cancel(jobId);
            } catch (RuntimeException ignored) {
            }
        }
    }
}
