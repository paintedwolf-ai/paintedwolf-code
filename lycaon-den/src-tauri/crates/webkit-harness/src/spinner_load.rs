//! Harness-only load for qualifying the composited layer reader under stress:
//! the page's main thread blocked, every CPU busy, or critical memory pressure.

use crate::driver::Driver;

/// Harness-only overload for qualifying the reader; nothing ships in Den.
#[derive(Clone, Copy)]
pub enum Load {
    /// The page runs synchronous busy loops, 5 s on and 1 s off, while the turn is parked.
    PageBusy,
    /// One `yes` per logical CPU from before the turn to the end.
    Cpu,
    /// `memory_pressure -S -l critical`, through `sudo -n`, held while the turn is parked.
    Memory,
}

impl Load {
    pub fn parse(name: &str) -> Option<Self> {
        match name {
            "page-busy" => Some(Self::PageBusy),
            "cpu" => Some(Self::Cpu),
            "memory" => Some(Self::Memory),
            _ => None,
        }
    }

    pub(crate) fn name(self) -> &'static str {
        match self {
            Self::PageBusy => "page-busy",
            Self::Cpu => "cpu",
            Self::Memory => "memory",
        }
    }
}


struct ManagedChild {
    child: std::process::Child,
    exited: bool,
}

/// Load processes this run started, stopped by PID when it ends.
#[derive(Default)]
pub(crate) struct LoadProcesses(Vec<ManagedChild>);

impl LoadProcesses {
    pub(crate) fn new() -> Self {
        Self(Vec::new())
    }

    fn spawn(&mut self, program: &str, args: &[&str]) {
        let child = std::process::Command::new(program)
            .args(args)
            .stdout(std::process::Stdio::null())
            .stderr(std::process::Stdio::null())
            .spawn()
            .unwrap_or_else(|error| panic!("start {program}: {error}"));
        self.0.push(ManagedChild {
            child,
            exited: false,
        });
    }

    /// Whether every load process is still running, so the load was applied.
    pub(crate) fn all_running(&mut self) -> bool {
        let mut running = true;
        for entry in &mut self.0 {
            if entry.exited {
                running = false;
                continue;
            }
            if !matches!(entry.child.try_wait(), Ok(None)) {
                entry.exited = true;
                running = false;
            }
        }
        running
    }

    /// Signals only children confirmed still running and reaps them, returning how many were signaled.
    fn stop_running(&mut self) -> usize {
        let mut signaled = 0;
        for entry in &mut self.0 {
            if entry.exited {
                continue;
            }
            if !matches!(entry.child.try_wait(), Ok(None)) {
                entry.exited = true;
                continue;
            }
            // SIGTERM, which sudo relays to the process it runs; SIGKILL would orphan it.
            // SAFETY: the PID is this run's own child, confirmed unreaped above.
            unsafe { libc::kill(entry.child.id() as libc::pid_t, libc::SIGTERM) };
            let _ = entry.child.wait();
            entry.exited = true;
            signaled += 1;
        }
        signaled
    }
}

impl Drop for LoadProcesses {
    fn drop(&mut self) {
        let _ = self.stop_running();
    }
}

pub(crate) fn start_load(den: &Driver, load: Load, processes: &mut LoadProcesses) {
    match load {
        Load::PageBusy => {
            den.eval("window.__spinnerComposite.busy(5000, 1000)");
        }
        Load::Cpu => {
            let cpus = std::thread::available_parallelism().map_or(1, usize::from);
            for _ in 0..cpus {
                processes.spawn("yes", &[]);
            }
        }
        // Simulating pressure needs root; `sudo -n` fails at once rather than prompt.
        // The simulation holds for the rest of the park, then resets itself.
        Load::Memory => processes.spawn("sudo", &["-n", "memory_pressure", "-S", "-l", "critical", "-s", "75"]),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::{Duration, Instant};

    #[test]
    fn already_exited_child_is_not_signaled_on_stop() {
        let mut processes = LoadProcesses::new();
        processes.spawn("true", &[]);
        let deadline = Instant::now() + Duration::from_secs(5);
        while processes.all_running() {
            assert!(Instant::now() < deadline, "true process did not exit in time");
            std::thread::sleep(Duration::from_millis(10));
        }
        assert_eq!(processes.stop_running(), 0, "reaped child must not be signaled");
    }

    #[test]
    fn running_child_is_signaled_and_reaped_once() {
        let mut processes = LoadProcesses::new();
        processes.spawn("sleep", &["60"]);
        assert!(processes.all_running(), "sleep child should still be running");
        assert_eq!(processes.stop_running(), 1, "running child must be signaled once");
        assert_eq!(processes.stop_running(), 0, "already stopped child must not be signaled again");
    }
}
