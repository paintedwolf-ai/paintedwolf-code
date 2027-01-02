//! The background cadence: a first check after launch, six-hourly checks, bounded retries.
use super::{check, download, emit, now, persistence, UpdateService};
use std::{path::Path, time::Duration};
use tauri::{AppHandle, Manager};
const FIRST_CHECK_SECS: u64 = 30;
const CHECK_INTERVAL_SECS: u64 = 6 * 60 * 60;
const DISABLED_RECHECK_SECS: u64 = 60 * 60;
/// A check that stepped aside for in-flight work retries soon without counting as a failure.
const BUSY_RETRY_SECS: u64 = 5 * 60;
pub(super) fn retry_delay(failures: u32) -> u64 {
    (1800u64.saturating_mul(1u64 << failures.saturating_sub(1).min(4))).min(CHECK_INTERVAL_SECS)
}
fn automatic_check_allowed(in_memory_enabled: bool, prefs_dir: Option<&Path>) -> bool {
    in_memory_enabled
        && prefs_dir
            .is_some_and(|dir| persistence::automatic_updates_allowed_in(dir, in_memory_enabled))
}
pub fn start_update_scheduler(app: AppHandle) {
    tauri::async_runtime::spawn(async move {
        let service = app.state::<UpdateService>();
        if service.inner.lock().await.state.development {
            return;
        }
        let mut wake = service.wake.subscribe();
        let mut delay = FIRST_CHECK_SECS;
        let mut failures = 0;
        loop {
            {
                let mut inner = service.inner.lock().await;
                inner.state.next_check_at = inner
                    .state
                    .automatic_updates_enabled
                    .then_some(now() + delay);
                emit(&app, &mut inner.state);
            }
            tokio::select! { _ = tokio::time::sleep(Duration::from_secs(delay)) => {}, _ = wake.changed() => {} }
            let enabled = service.inner.lock().await.state.automatic_updates_enabled;
            let allowed = tauri::async_runtime::spawn_blocking(move || {
                let prefs_dir = persistence::preferences_dir().ok();
                automatic_check_allowed(enabled, prefs_dir.as_deref())
            })
            .await
            .unwrap_or(false);
            if !allowed {
                delay = DISABLED_RECHECK_SECS;
                continue;
            }
            let generation = service
                .generation
                .load(std::sync::atomic::Ordering::Acquire);
            let checked = check::run_check(&app, true).await;
            let downloaded = download::automatic(&app).await;
            if !service.current(generation) {
                delay = 0;
                continue;
            }
            delay = match (checked, downloaded) {
                (Ok(check::Check::Skipped(_)), _) => BUSY_RETRY_SECS,
                (Err(_), _) | (_, Err(_)) => {
                    failures += 1;
                    retry_delay(failures) + rand::random::<u8>() as u64
                }
                _ => {
                    failures = 0;
                    CHECK_INTERVAL_SECS
                }
            };
        }
    });
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::update_service::UpdateChannel;

    #[test]
    fn scheduler_reads_stored_automatic_updates_setting_before_checking() {
        let root = crate::test_support::TempDir::new("scheduler-stored-pref");
        let prefs_dir = root.join("updates");
        std::fs::create_dir_all(&prefs_dir).unwrap();
        // First use (absent preferences) follows in-memory setting.
        assert!(automatic_check_allowed(true, Some(&prefs_dir)));
        assert!(!automatic_check_allowed(false, Some(&prefs_dir)));

        // Another installation switched automatic updates off on disk.
        persistence::write_preferences(
            &prefs_dir,
            &persistence::Preferences {
                format_version: 2,
                automatic_updates_enabled: false,
                channel: UpdateChannel::Stable,
                rollout_bucket: 0,
            },
        )
        .unwrap();
        assert!(!automatic_check_allowed(true, Some(&prefs_dir)));

        // Switching back on resumes automatic checks.
        persistence::write_preferences(
            &prefs_dir,
            &persistence::Preferences {
                format_version: 2,
                automatic_updates_enabled: true,
                channel: UpdateChannel::Stable,
                rollout_bucket: 0,
            },
        )
        .unwrap();
        assert!(automatic_check_allowed(true, Some(&prefs_dir)));
    }
}
