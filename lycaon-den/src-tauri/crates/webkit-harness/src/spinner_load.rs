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


/// Load processes this run started, stopped by PID when it ends.
pub(crate) struct LoadProcesses(pub(crate) Vec<std::process::Child>);

impl LoadProcesses {
    fn spawn(&mut self, program: &str, args: &[&str]) {
        let child = std::process::Command::new(program)
            .args(args)
            .stdout(std::process::Stdio::null())
            .stderr(std::process::Stdio::null())
            .spawn()
            .unwrap_or_else(|error| panic!("start {program}: {error}"));
        self.0.push(child);
    }

    /// Whether every load process is still running, so the load was applied.
    pub(crate) fn all_running(&mut self) -> bool {
        self.0.iter_mut().all(|child| matches!(child.try_wait(), Ok(None)))
    }
}

impl Drop for LoadProcesses {
    fn drop(&mut self) {
        for child in &mut self.0 {
            // SIGTERM, which sudo relays to the process it runs; SIGKILL would orphan it.
            // SAFETY: the PID is this run's own child, not yet reaped.
            unsafe { libc::kill(child.id() as libc::pid_t, libc::SIGTERM) };
            let _ = child.wait();
        }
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
