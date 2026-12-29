use super::{now, NativeUpdateState};

pub(super) fn record(state: &mut NativeUpdateState) {
    record_with(state, |bytes| {
        let dir = crate::config_dir::host_config_dir()?;
        crate::diagnostic_log::append(&dir.join("updates.log"), bytes)
            .map_err(|err| err.to_string())
    });
}

fn record_with(
    state: &mut NativeUpdateState,
    write: impl FnOnce(&[u8]) -> Result<(), String>,
) {
    if state.last_error == state.diagnostic_error {
        return;
    }
    let Some(error) = state.last_error.clone() else {
        state.diagnostic_error = None;
        return;
    };
    let record = serde_json::json!({
        "timestamp": now(), "running_version": state.running_version,
        "channel": state.channel, "discovery": state.discovery,
        "installation": state.installation, "error": &error,
    });
    if write(format!("{record}\n").as_bytes()).is_ok() {
        state.diagnostic_error = Some(error);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::update_service::{Failure, InstallSource, UpdateChannel, UpdateError};

    #[test]
    fn records_failure_transitions_and_preserves_the_original_cause() {
        let mut state = NativeUpdateState::new(
            "1.0.2".into(),
            UpdateChannel::Preview,
            InstallSource::DirectDownload,
        );
        record_with(&mut state, |_| panic!("no failure"));
        state.last_error = Some(UpdateError::new(
            Failure::FeedRejected,
            "latest.json.sig returned HTTP 404",
        ));
        let mut writes = 0;
        record_with(&mut state, |bytes| {
            writes += 1;
            let record: serde_json::Value = serde_json::from_slice(bytes).unwrap();
            assert_eq!(record["channel"], "preview");
            assert_eq!(record["running_version"], "1.0.2");
            assert_eq!(record["error"]["code"], "feed_rejected");
            assert_eq!(
                record["error"]["detail"],
                "latest.json.sig returned HTTP 404"
            );
            Ok(())
        });
        assert_eq!(writes, 1);
        record_with(&mut state, |_| panic!("duplicate failure"));
        state.last_error = None;
        record_with(&mut state, |_| panic!("recovery is not a failure"));
        state.last_error = Some(Failure::FeedRejected.into());
        record_with(&mut state, |_| {
            writes += 1;
            Ok(())
        });
        assert_eq!(writes, 2);
    }

    #[test]
    fn failed_append_does_not_mark_error_recorded_and_retries_on_next_call() {
        let mut state = NativeUpdateState::new(
            "1.0.2".into(),
            UpdateChannel::Preview,
            InstallSource::DirectDownload,
        );
        state.last_error = Some(UpdateError::new(
            Failure::FeedRejected,
            "transient write failure",
        ));

        let mut attempts = 0;
        record_with(&mut state, |_| {
            attempts += 1;
            Err("disk full".into())
        });
        assert_eq!(attempts, 1);
        assert_eq!(
            state.diagnostic_error, None,
            "failed append must not mark diagnostic_error as recorded"
        );

        record_with(&mut state, |_| {
            attempts += 1;
            Ok(())
        });
        assert_eq!(attempts, 2);
        assert_eq!(state.diagnostic_error, state.last_error);

        record_with(&mut state, |_| panic!("duplicate failure after successful write"));
    }
}
