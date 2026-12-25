//! Auxiliary children execute a retained engine from the running desktop generation.
use super::installation::Refusal;
use installed_manifest::{Executable, Manifest};
use crate::installation_mode::InstallationMode;
use std::fs::{File, Metadata};
use std::os::fd::AsRawFd;
use std::os::unix::fs::MetadataExt;
use std::path::{Path, PathBuf};
use std::sync::{Mutex, OnceLock};

const ENGINE: &str = "bin/pw";

static RETAINED: OnceLock<Option<RetainedEngine>> = OnceLock::new();

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum AdmissionError {
    Package(Refusal),
    NixGeneration,
    UnqualifiedInstallation,
}

struct RetainedEngine {
    root: PathBuf,
    running: PathBuf,
    /// Who must own a package's files; a Nix generation has no such rule, because its
    /// layout permits this user's helper execution and the vault service enforces
    /// administrator-selected custody trust.
    owner: Option<u32>,
    state: Mutex<State>,
}

struct State {
    opened: Option<InstalledFiles>,
    verified: Option<VerifiedEngine>,
}

struct InstalledFiles {
    manifest: File,
    running: File,
    engine: File,
}

struct VerifiedEngine {
    file: File,
    expected: Executable,
    stamp: Stamp,
}

/// Opens the files before package replacement can change their paths. Nothing is read here:
/// the window waits for this.
pub(super) fn setup() {
    let installation = InstallationMode::current();
    let _ = RETAINED.set(RetainedEngine::open(&installation, Path::new("/proc/self/exe")));
}

/// Reads and hashes the installation the first time, so it belongs on a blocking thread.
pub(crate) fn command() -> Result<tokio::process::Command, AdmissionError> {
    RETAINED
        .get()
        .and_then(Option::as_ref)
        .ok_or(AdmissionError::UnqualifiedInstallation)?
        .command()
}

impl RetainedEngine {
    fn open(installation: &InstallationMode, running: &Path) -> Option<Self> {
        let (root, owner) = match installation {
            InstallationMode::Package { root } => (root, Some(0)),
            InstallationMode::Nix { root, .. } => (root, None),
            InstallationMode::Bundle | InstallationMode::Developer => return None,
        };
        Some(Self::open_at(root, running, owner))
    }

    fn open_at(root: &Path, running: &Path, owner: Option<u32>) -> Self {
        let opened = InstalledFiles::open(root, running)
            .inspect_err(|cause| eprintln!("Installed engine not retained: {cause}"))
            .ok();
        Self {
            root: root.to_path_buf(),
            running: running.to_path_buf(),
            owner,
            state: Mutex::new(State { opened, verified: None }),
        }
    }

    /// Only a verified engine is kept. After a refusal the installation is read again.
    fn command(&self) -> Result<tokio::process::Command, AdmissionError> {
        let mut state = self.state.lock().unwrap();
        if let Some(engine) = &mut state.verified {
            match engine.recheck() {
                Ok(()) => return Ok(engine.command()),
                Err(cause) => eprintln!("Retained engine refused: {cause}"),
            }
            state.verified = None;
        }
        let retained = match &state.opened {
            Some(files) => files.verify(&self.root, self.owner),
            None => Err("not opened at start".into()),
        };
        let engine = retained
            .or_else(|cause| {
                eprintln!("Retained engine refused: {cause}");
                InstalledFiles::open(&self.root, &self.running)?.verify(&self.root, self.owner)
            })
            .map_err(|cause| {
                eprintln!("Installed engine refused: {cause}");
                self.refusal()
            })?;
        let command = engine.command();
        state.opened = None;
        state.verified = Some(engine);
        Ok(command)
    }

    fn refusal(&self) -> AdmissionError {
        if self.owner.is_none() {
            return AdmissionError::NixGeneration;
        }
        AdmissionError::Package(match File::open(&self.running) {
            Ok(running) => Refusal::now(&self.root, &running),
            Err(_) => Refusal::Unverifiable,
        })
    }
}

impl InstalledFiles {
    fn open(root: &Path, running: &Path) -> Result<Self, String> {
        let open = |path: &Path| {
            File::open(path).map_err(|error| format!("{} unreadable: {error}", path.display()))
        };
        Ok(Self {
            manifest: open(&root.join("manifest.json"))?,
            running: open(running)?,
            engine: open(&root.join(ENGINE))?,
        })
    }

    fn verify(&self, root: &Path, owner: Option<u32>) -> Result<VerifiedEngine, String> {
        let metadata = |file: &File| file.metadata().map_err(|error| error.to_string());
        let engine = metadata(&self.engine)?;
        for (name, file) in [("manifest", &metadata(&self.manifest)?), ("engine", &engine)] {
            if owner.is_some_and(|uid| file.uid() != uid || file.mode() & 0o022 != 0) {
                return Err(format!("others may change the {name}"));
            }
        }
        if !engine.is_file() || engine.mode() & 0o111 == 0 {
            return Err("engine is not an executable file".into());
        }
        let manifest = Manifest::from_file(&self.manifest, root)?;
        manifest.verify_running(&self.running)?;
        let expected = manifest.verify(&root.join(ENGINE), &self.engine)?.clone();
        let file = self.engine.try_clone().map_err(|error| error.to_string())?;
        VerifiedEngine { file, expected, stamp: Stamp::of(&engine) }.settled()
    }
}

impl VerifiedEngine {
    /// Hashes the engine again only when its file changed. A package upgrade changes it once,
    /// by taking away its name.
    fn recheck(&mut self) -> Result<(), String> {
        let now = Stamp::of(&self.file.metadata().map_err(|error| error.to_string())?);
        if now == self.stamp {
            return Ok(());
        }
        let file = &self.file;
        self.expected
            .verify_file(file)
            .map_err(|error| format!("engine {error}"))?;
        self.stamp = now;
        Ok(())
    }

    /// The engine did not change while it was read.
    fn settled(mut self) -> Result<Self, String> {
        self.recheck()?;
        Ok(self)
    }

    /// The kernel resolves the retained descriptor before closing it during ELF exec.
    fn command(&self) -> tokio::process::Command {
        tokio::process::Command::new(format!("/proc/self/fd/{}", self.file.as_raw_fd()))
    }
}

/// What the file system records when the bytes of an open file may have changed.
#[derive(Clone, Copy, PartialEq, Eq)]
struct Stamp {
    size: u64,
    modified: (i64, i64),
    changed: (i64, i64),
}

impl Stamp {
    fn of(metadata: &Metadata) -> Self {
        Self {
            size: metadata.len(),
            modified: (metadata.mtime(), metadata.mtime_nsec()),
            changed: (metadata.ctime(), metadata.ctime_nsec()),
        }
    }
}

#[cfg(test)]
mod tests;
