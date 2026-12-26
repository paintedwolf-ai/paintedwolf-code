//! Auxiliary children execute a retained engine from the running desktop generation.
use super::installation::{record_refusal, PackageRefusal, Refused};
use installed_manifest::{Executable, Manifest};
use crate::installation_mode::InstallationMode;
use std::fs::{File, Metadata};
use std::os::fd::AsRawFd;
use std::os::unix::fs::MetadataExt;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex, OnceLock};

const ENGINE: &str = "bin/pw";

static RETAINED: OnceLock<Option<RetainedEngine>> = OnceLock::new();

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum AdmissionError {
    Package(PackageRefusal),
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

enum State {
    Opened(InstalledFiles),
    Verified(VerifiedEngine),
    /// Nothing is retained, with the reason.
    Lost(String),
}

/// Keep this value alive through spawn: the command names the open file by its number.
pub(crate) struct EngineCommand {
    pub(crate) command: tokio::process::Command,
    _image: Arc<File>,
}

struct InstalledFiles {
    manifest: File,
    running: File,
    engine: Arc<File>,
}

struct VerifiedEngine {
    file: Arc<File>,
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
pub(crate) fn command() -> Result<EngineCommand, AdmissionError> {
    RETAINED
        .get()
        .and_then(Option::as_ref)
        .ok_or(AdmissionError::UnqualifiedInstallation)?
        .command()
        .map_err(|refused| {
            record_refusal(&refused.cause);
            refused.kind
        })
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
        let state = InstalledFiles::open(root, running).map_or_else(State::Lost, State::Opened);
        Self {
            root: root.to_path_buf(),
            running: running.to_path_buf(),
            owner,
            state: Mutex::new(state),
        }
    }

    /// Only a verified engine is kept. After a refusal the installation is read again.
    fn command(&self) -> Result<EngineCommand, Refused<AdmissionError>> {
        let mut state = self.state.lock().unwrap();
        let retained = match &mut *state {
            State::Verified(engine) => match engine.recheck() {
                Ok(()) => return Ok(engine.command()),
                Err(cause) => {
                    *state = State::Lost(cause.clone());
                    Err(cause)
                }
            },
            State::Opened(files) => files.verify(&self.root, self.owner),
            State::Lost(cause) => Err(cause.clone()),
        };
        let engine = retained.or_else(|retained| {
            InstalledFiles::open(&self.root, &self.running)
                .and_then(|files| files.verify(&self.root, self.owner))
                .map_err(|installed| Refused {
                    kind: self.refusal(),
                    cause: format!("{installed}; retained: {retained}"),
                })
        })?;
        let command = engine.command();
        *state = State::Verified(engine);
        Ok(command)
    }

    fn refusal(&self) -> AdmissionError {
        if self.owner.is_none() {
            return AdmissionError::NixGeneration;
        }
        AdmissionError::Package(match File::open(&self.running) {
            Ok(running) => PackageRefusal::now(&self.root, &running),
            Err(_) => PackageRefusal::Unverifiable,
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
            engine: Arc::new(open(&root.join(ENGINE))?),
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
        VerifiedEngine { file: self.engine.clone(), expected, stamp: Stamp::of(&engine) }.settled()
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
    fn command(&self) -> EngineCommand {
        EngineCommand {
            command: tokio::process::Command::new(format!("/proc/self/fd/{}", self.file.as_raw_fd())),
            _image: self.file.clone(),
        }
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
