# Den

Den is the desktop client. It handles interaction, navigation, layout, and rendering while treating the sidecar as the authority for projects, sessions, workflows, tools, approvals, evidence, and durable outcomes.

**See also:** [Architecture](architecture.md#system-shape) · [Host contract](host-contract.md) · [Project space](project-space.md) · [Den session switch](den-session-switch.md) · [Den chat items](den-chat-items.md) · [Accessibility](accessibility.md)

---

## Client authority

Den may implement complex local behavior (focus, panes, shortcuts, drafts, virtualization, window placement) but never becomes a second source of product truth.

| Host authority | Client presentation |
|----------------|---------------------|
| Project/session identity and lifecycle | Focused project and visible stage intent |
| Workflow phase, gates, choices, and approvals | How those controls are arranged and focused |
| Tool outcome, process state, workers, and evidence | Activity-span projection, disclosure, animation, and navigation |
| Source bytes and editor-document durability | Editor view state, selection, tabs, and layout |
| Settings effects and contribution frame | Form drafts and local interaction feedback |
| Managed-secret reveal and chat unlock: eligibility, challenge, unlock lifetime, and audit | Native user-presence prompt, ephemeral remasked presentation, and reporting screen lock, sleep, and quit |
| Events and resource revisions | Cache invalidation, hydration, and rendering |

If a rendering decision requires two host projections, Den waits until they describe one coherent scope. It does not fill a gap by inspecting transcript wording or an older project cache.

## Linux capability contract

The Linux release uses the same host contracts and client stores. An OS adapter
owns native effects and reports capability facts; feature code must not infer
support from a platform name or treat a successful no-op as implementation.
The release target catalog is [`packaging/release-platforms.json`](../packaging/release-platforms.json).
Both Linux architectures are public release targets. Catalog selection does not
establish installed or final-artifact qualification. Broad compatibility uses
shared workflows and protocol-based native effects; a named
adapter owns an environment-specific effect when standards or toolkit behavior
do not preserve the required outcome.

The table maps each user outcome to its shared owner, the Linux adapter, its
verification, and the issue that owns what remains. “Shared” means one
implementation owns the workflow on every platform. Verification has three tiers:

- **CI:** Ubuntu runners run `test:full` and `den:test:rust` with Xvfb and
  headless sway fixtures. `test:confine:linux`
  runs applied confinement on amd64 and arm64. `den:webkit:atspi` checks
  WebKitGTK accessibility text attributes in the merge queue, nightly, and at
  release.
- **Package source:** release preparation builds, stages and audits DEB, RPM and
  pacman packages and the Nix closures for both architectures once per source,
  without publication authority; packaging pull requests run it through
  `linux-candidates`. Nix delivery imports the prepared closures. A build does
  not qualify installation.
- **Installed:** installed-package qualification of a candidate on the
  [native qualification matrix](#native-qualification-matrix) (row checklist in
  [#456](https://github.com/paintedwolf-ai/paintedwolf-code/issues/456)).
  A row is release evidence only from this tier. The support contract is owned
  by [#444](https://github.com/paintedwolf-ai/paintedwolf-code/issues/444);
  completing that contract does not complete installed qualification or release
  admission under [#457](https://github.com/paintedwolf-ai/paintedwolf-code/issues/457).

| User outcome | Shared owner and Linux adapter | Verification | Issue |
|--------------|--------------------------------|--------------|-------|
| Chats, workflows, approvals, provider setup, and MCP | Host `internal/session`, `internal/workflow`, `internal/llm`, `internal/mcp`; Den stores and feature surfaces render in WebKitGTK; engine-keyed crash avoidance in `platform/desktop/webkit-atspi-workaround.ts` ([Accessibility](accessibility.md#webkitgtk-at-spi-workaround)) | CI: `test:full`, `den:test`, `den:webkit:atspi`. Installed: reconnect, cancellation, tool refusal, and provider authentication journeys | [#456](https://github.com/paintedwolf-ai/paintedwolf-code/issues/456) |
| Files, editor, search, review, and watching | Host `internal/editordoc`, `internal/projectsource`, `internal/search`, `internal/repochange`; Den `files/`; inotify watching reports `watch_limit_reached` on the wire, but Den does not show it yet | CI: `test:full`. Installed: outside edits, atomic save, rename, watch overflow, permissions, recovery | [#452](https://github.com/paintedwolf-ai/paintedwolf-code/issues/452) |
| Local decision model (Bialy) | Host `internal/decide/bialy`; the engine runs on a hardware Vulkan GPU on Linux, as on MLX on macOS, never on the processor or a software rasterizer. Without one it reports `no_gpu`, the app says a Vulkan graphics card is needed, and decisions fall back to their lexical and default paths ([Decision engine](decision-engine.md#where-it-runs)) | CI: `decide:test`, `test:full`. Installed: GPU host meets the 1000 ms reference budget on Vulkan; a GPU-less guest shows the `no_gpu` notice | [#455](https://github.com/paintedwolf-ai/paintedwolf-code/issues/455) |
| Local generation model requirements | The generation host reports the memory kind in `LocalGenerationStatus`. Setup and Settings show system memory for macOS MLX and GPU memory for Linux Vulkan, including when Den connects to another device. | CI: native generation tier tests and Den model selector tests. | [#2650](https://github.com/paintedwolf-ai/paintedwolf-code/pull/2650), [#2651](https://github.com/paintedwolf-ai/paintedwolf-code/pull/2651) |
| Command, terminal, background work, and authenticated Git | Host `internal/exec`, `internal/userpath`, `internal/gitexec`, `internal/gitcredential`; the desktop launch resolves the account's login shell; SSH-agent discovery; bundled static Git with `GIT_SSL_CAINFO` and a per-host proxy ([Git](git.md)) | CI: `test:full`. Installed: desktop-launched PATH, SSH and signing, HTTPS and LFS, on KDE and arm64 | [#47](https://github.com/paintedwolf-ai/paintedwolf-code/issues/47), [#733](https://github.com/paintedwolf-ai/paintedwolf-code/issues/733) |
| Execute code admitted by the platform authority | Immutable application generation plus administrator-installed module roots in the protected Linux mount view; user-writable files cannot supply executable mappings. macOS uses Apple signatures and library validation. An unneeded root-installed library remains admissible; in-memory loading by already compromised code is a residual on both platforms ([Security](security.md#protected-linux-launch)) | Native launch and late-volume attachment contracts; installed qualification on both architectures. Residual authority follows the platform contract | [#1145](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1145), [#1121](https://github.com/paintedwolf-ai/paintedwolf-code/issues/1121) |
| Stored credentials survive restart and recovery | Host `internal/credentialstore`; on packaged installs the `pw-vault-identity` system service holds the identity, with no app-password fallback ([Secrets § Credential vault](secrets.md#credential-vault)); launcher verification and non-dumpable processes protect it | CI: `test:full` (`vaultidentity`, `launchverify`, custody). Installed: fresh, existing, and damaged vaults; missing service; backup and restore; refused launchers; ptrace denial | [#448](https://github.com/paintedwolf-ai/paintedwolf-code/issues/448), [#756](https://github.com/paintedwolf-ai/paintedwolf-code/issues/756), [#754](https://github.com/paintedwolf-ai/paintedwolf-code/issues/754) |
| Confirm the person before reveal or unlock | Den `src-tauri/src/presence/linux.rs`: polkit `CheckAuthorization` on `dev.paintedwolf.code.confirm-presence` (`linux_user_presence`); unavailable system authentication refuses the operation ([Secrets § Unlocking a chat](secrets.md#unlocking-a-chat-and-revealing-a-value)) | CI: `den:test:rust`, `test:full`. Installed: a typed-password reveal and unlock, the KDE agent, cancel, expiry, wrong window, and lock during the prompt | [#755](https://github.com/paintedwolf-ai/paintedwolf-code/issues/755) |
| End unlocks when the person steps away | Host vault owns unlock lifetime; Den `src-tauri/src/vault_lock/linux.rs` ends unlocks on lock, sleep and user switch as macOS does wherever the locker is observable (logind's session with an answering screen saver service, or a `LockedHint` seen true); where it is not, as with lockers that bypass logind on wlroots compositors, Hyprland and i3, it falls back to the display server's input idle (`vault_lock/linux/idle.rs`: Wayland `ext_idle_notifier_v1`, GNOME Shell's idle monitor bound to the compositor process, X11 MIT-SCREEN-SAVER) at the engine's unlock idle period and locks with `away`. With neither, presence is unavailable with a typed reason | CI: `den:test:rust` (private logind, screen-saver and idle-monitor buses; in-test compositor; Xvfb). Installed: GNOME, KDE and Xfce lock with `screen_locked` and no `away`; sway, Hyprland and i3 idle with `away`; real suspend; lock during a presence prompt | [#45](https://github.com/paintedwolf-ai/paintedwolf-code/issues/45) |
| Contain tools and their descendants | Host `internal/confine`, `internal/toolexecution`, `internal/isolation`; `confine/linuxsandbox` applies the same policy with namespaces, Landlock, and seccomp, fails closed with a typed `confine.LinuxCapabilities` reason, and the package's AppArmor profile admits it under restricted user namespaces ([Security § Platform coverage](security.md#platform-coverage)). Den does not show the capability or the unavailable reason yet | CI: `test:confine:linux` (amd64, arm64), release `platform-lanes`. Installed: helpers inside the boundary on the oldest supported kernel, default-policy Ubuntu with and without the profile, Fedora with SELinux enforcing | [#445](https://github.com/paintedwolf-ai/paintedwolf-code/issues/445), [#194](https://github.com/paintedwolf-ai/paintedwolf-code/issues/194), [#196](https://github.com/paintedwolf-ai/paintedwolf-code/issues/196) |
| Browse, capture, and analyze documents | Host browser, capture, visual/document extraction, and scan owners; the managed browser runs inside the boundary; OCR runs the bundled Tesseract confined (`visualscreen/ocr_linux.go`) | CI: `test:confine:linux` browser leg, `test:full`. Installed: browser workflows, OCR, redacted send, and capture on both architectures | [#43](https://github.com/paintedwolf-ai/paintedwolf-code/issues/43), [#454](https://github.com/paintedwolf-ai/paintedwolf-code/issues/454) |
| Route host and desktop networking through system configuration | Host `internal/systemproxy` resolves GNOME `org.gnome.system.proxy` and KDE `kioslaverc` behind explicit `HTTPS_PROXY`/`NO_PROXY`; bundled Git and Git LFS receive the same policy per host; PAC and WPAD are refused with explicit-configuration guidance; `pw diagnostics system-proxy <url>` shows the resolution. The update feed transport uses no proxy | CI: `test:full`. Installed: KDE auto-detect refusal, an authenticated proxy, configuration changes | [#453](https://github.com/paintedwolf-ai/paintedwolf-code/issues/453) |
| Notify and open the correct chat | Den `platform/desktop/notifications.ts` owns delivery decisions; `src-tauri/src/notifications/linux` is a bounded session-bus adapter with service-owned replacement, clearing, and optional actions and activation tokens | CI: `den:test:rust`, `den:test`. Installed: GNOME, KDE, dunst, and X11 daemons; click-through activation; background chats | [#451](https://github.com/paintedwolf-ai/paintedwolf-code/issues/451) |
| Keep active work awake | Host `internal/hostpower`: one lease over the login manager's (systemd-logind or elogind) `sleep` block lock and the desktop portal's Suspend inhibitor attributed to `dev.paintedwolf.code`, running or activatable; each unusable layer reports a typed reason with its native cause | CI: `test:full`. Installed: automatic suspend, explicit-suspend overrides, service loss, and an elogind host | [#46](https://github.com/paintedwolf-ai/paintedwolf-code/issues/46), [#733](https://github.com/paintedwolf-ai/paintedwolf-code/issues/733) |
| Use native window chrome and multiple windows | `src-tauri/src/windows/`: client-side decorations; `linux_decorations.rs` follows the Settings portal button layout and title bar click actions (`linux_titlebar.rs` lowers the window and opens its window menu); `WindowControls` places the buttons and app menu; `linux_frame.rs` keeps GTK's frame. Under server-side decorations the shell still draws its own strip | CI: `den:test:rust`, `den:test`. Installed: KDE, X11, sway tiling, 150% and 200% scaling, multi-monitor, restored geometry | [#446](https://github.com/paintedwolf-ai/paintedwolf-code/issues/446) |
| Use keyboard, menus, pointer, clipboard, and text input | Den shortcut and keymap owners; `in-window-app-menu.ts` carries every app menu action, with F10 and Ctrl chords ([keyboard shortcuts](keyboard-shortcuts.md#linux-conventions)); clipboard through the GTK display connection (above) | CI: `den:test`, `den:test:rust` clipboard fixtures. Installed: IME, dead keys, non-US layouts, primary selection, drag and drop, Plasma Wayland clipboard, a window manager without a clipboard manager | [#447](https://github.com/paintedwolf-ai/paintedwolf-code/issues/447), [#751](https://github.com/paintedwolf-ai/paintedwolf-code/issues/751) |
| Follow appearance and accessibility preferences | Den `platform/desktop/{system-appearance,accessibility-text-size}.ts`; `windows/linux_desktop_settings` reads color scheme, contrast, accent, reduced motion, and text scale from `org.freedesktop.portal.Settings` and follows changes ([Accessibility § Linux desktop preferences](accessibility.md#linux-desktop-preferences)) | CI: `den:test:rust`, `den:webkit:atspi`. Installed: Orca workflows, a KDE portal backend | [#48](https://github.com/paintedwolf-ai/paintedwolf-code/issues/48) |
| Open files, reveal locations, launch editors, pick folders, and restore trash | Den `platform/files/`; desktop opening and editor discovery through desktop entries; host `internal/desktoptrash` with same-volume files and `.trashinfo` metadata. The GTK folder picker has no parent window and no size bound yet | CI: `test:full`, `den:test:rust`. Installed: external opening, cross-volume trash, restore, multi-window quit with no orphaned engine, small resolutions | [#452](https://github.com/paintedwolf-ai/paintedwolf-code/issues/452), [#790](https://github.com/paintedwolf-ai/paintedwolf-code/issues/790) |
| Back up, upgrade, and restore durable state | Host `internal/backup`, `internal/db`, `internal/sourceblob`; recovery points share source bodies by hard link where the filesystem has no reflink | CI: `test:full` (ext4 fixtures). Installed: disk use and restore after a package upgrade on ext4 and Btrfs | [#41](https://github.com/paintedwolf-ai/paintedwolf-code/issues/41) |
| Learn about and apply updates | Den `src-tauri/src/update_service/`; the Linux adapter is check-only: `linux_install.rs` finds the owning package, and Settings separates the signed upstream release from unknown package-source availability ([Updates](dev-tasks.md#updates)). Configured source/channel/hold queries remain #450 | CI: `den:test:rust`. Installed: the notice after publication, withdrawal, and upgrade from a rehearsal repository | [#450](https://github.com/paintedwolf-ai/paintedwolf-code/issues/450), [#759](https://github.com/paintedwolf-ai/paintedwolf-code/issues/759) |
| Launch from the desktop and the command line | The package installs `/usr/bin/pw`, `/usr/bin/pw-logs`, and `dev.paintedwolf.code.desktop`; a second launch activates the running instance ([Linux packages](dev-tasks.md#linux-packages)) | Candidate: staging audit. Installed: KDE and window-manager launchers, upgrade while running, Unicode and encoded-URI arguments | [#736](https://github.com/paintedwolf-ai/paintedwolf-code/issues/736) |
| Start the packaged engine and detect unsupported hosts | Den `src-tauri/src/sidecar/`; host `internal/preflight` compares the kernel and glibc with `internal/platformfloor/linux_floor.txt`; package dependencies carry the WebKitGTK and GTK floors; disk availability uses `statfs` | CI: `test:full`. Candidate: staging audit. Installed: missing libraries, low space, startup failure and recovery on each family's floor release | [#731](https://github.com/paintedwolf-ai/paintedwolf-code/issues/731), [#51](https://github.com/paintedwolf-ai/paintedwolf-code/issues/51) |
| Run local decision, scanning, and document helpers | Host `internal/decide`, `internal/scan`, `internal/documentcore`; pinned native executables for both architectures, including OpenGrep | CI: `test:full`, `test:confine:linux`. Candidate: arm64 staging. Installed: scans and documents on both architectures; performance against declared thresholds | [#49](https://github.com/paintedwolf-ai/paintedwolf-code/issues/49), [#455](https://github.com/paintedwolf-ai/paintedwolf-code/issues/455) |
| Install and consume a complete release | `packaging/release-platforms.json`, the package manifest, signed packages and repositories, and the publication scripts | Candidate: `linux-candidates`. Installed: install, upgrade, removal, and downgrade refusal on every family and architecture; download authenticity | [#758](https://github.com/paintedwolf-ai/paintedwolf-code/issues/758), [#759](https://github.com/paintedwolf-ai/paintedwolf-code/issues/759), [#50](https://github.com/paintedwolf-ai/paintedwolf-code/issues/50), [#457](https://github.com/paintedwolf-ai/paintedwolf-code/issues/457) |

The Go session transport lives in `internal/linuxbus`; native feature owners select protocol names and authorize operations. Discovery reports the current unique owner or an installed activation contract without starting the service. Power inhibition can request an idle activatable provider, and its actual call still determines whether inhibition succeeds. Permission denial, unsupported operations, service disconnection, and cancellation retain structured causes. Tauri adapters own their separate connections and shell authority; shared protocol discovery does not grant an effect in either process.

Session power inhibition binds acquisition, portal attribution, and release to one unique D-Bus owner. Owner loss ends that inhibition even when the bus remains connected, and the controller releases the ended connection before recovering active work. A replacement service receives a fresh request; an earlier cookie or portal request cannot release its inhibition. These protocol contracts work without a systemd user manager. Installed elogind, Artix/OpenRC custody, real lock/suspend, and desktop-launch qualification remain tracked in #733 and their feature issues.

### Native qualification matrix

The authoritative scope is
[`packaging/linux/support-matrix.json`](../packaging/linux/support-matrix.json).
It combines user capabilities, installation modes, architectures and named
representative environments. Its expansion in
[`scripts/linux_release/support_matrix.py`](../scripts/linux_release/support_matrix.py) assigns
each required row a stable identity, scenarios, implementing issues and required
execution tier. Native field qualification consumes these same rows and must not
maintain an independent workflow inventory. It is milestone evidence; release
admission is the shared exact-source Qualification record.

Conversation semantics, including provider setup, tool receipts and durable reply
recovery, are qualified once at 100% scaling for each required environment,
installation, architecture and release. Their host state does not vary with
monitor scale. Fractional-scale and mixed-monitor requirements remain with the
scale-sensitive capabilities. Input and accessibility checks must include provider
and approval dialogs: visible controls, keyboard focus, text overflow and usable
actions at the declared scales. Existing campaign evidence retains its captured
requirements; changing this catalog does not promote an older partial campaign.

The scope covers Linux amd64 and arm64 on Ubuntu 24.04 and later, Debian 13 and
later, maintained Fedora releases satisfying the declared floors, RHEL 10
compatibles, native Arch-family packages, and NixOS. Arch Linux supplies the
amd64 representative; [Arch Linux ARM](https://archlinuxarm.org/about/downloads)
supplies the aarch64 representative. Artix/OpenRC with elogind has distinct amd64
rows for current Plasma on Wayland and Xfce on X11; neither implies that Artix
supplies arm64. Plasma 6.8 removed the X11 session, and the current Artix
`plasma-workspace` package conflicts with the retained `plasma-x11-session`
package. Xfce 4.20 retains X11 support, so OpenRC/X11 qualification remains
explicit rather than relying on an incompatible Plasma combination. See the
[KDE 6.8 changelog](https://kde.org/announcements/changelogs/plasma/6/6.7.5-6.8.0/),
[Xfce 4.20 tour](https://www.xfce.org/about/tour420/), and current Artix
[world](https://pkgpool.artixlinux.org/repos/world/os/x86_64/) and
[galaxy](https://pkgpool.artixlinux.org/repos/galaxy/os/x86_64/) repository metadata.
Both rows retain every required installation mode, scenario, scale and OpenRC
custody obligation. Record the exact package inventory; preparation or an older
ISO does not qualify a current rolling session. NixOS includes
[26.05 stable](https://nixos.org/manual/nixos/stable/index.html) and a pinned
nixos-unstable revision. Record exact maintained releases, repositories and
input revisions when qualifying. Runtime and protocol compatibility determine admission.
Distro and desktop names identify qualification environments, not runtime
feature switches.

Desktop evidence covers:

- GNOME and Plasma;
- GTK/Xapp desktops such as Xfce, Cinnamon, and MATE;
- LXQt and COSMIC;
- wlroots/Sway and Hyprland;
- other commonly used portal and compositor families;
- standalone X11 window managers such as i3, Awesome, bspwm, and Openbox.

New environments that use the same native protocols should work through the
existing adapters, without feature-specific name registration. Each required
difference has a named effect owner and a qualification case.

Cases distinguish:

- native Wayland, XWayland, and X11;
- service and portal versions;
- standard and fractional scaling;
- default security policy: AppArmor-restricted user namespaces on Ubuntu, and
  SELinux enforcing on Fedora and RHEL.

Installation modes remain separate even when they share the same payload:

| Installation mode | Installation and integration | Updates and qualification |
|-------------------|------------------------------|---------------------------|
| deb and rpm | #758 owns package identity; #736 owns launchers | #759/#450 own delivery and notices; #456 qualifies installed workflows |
| pacman | #940 owns packages; #941 owns Arch/systemd and Artix/OpenRC integration | #942 owns signed repositories; #943 qualifies installed workflows |
| NixOS system module | #927/#928 own the closure and running layout; #929 owns administrator-selected generation trust | #931 owns pins and generation updates; #932 qualifies installed workflows |
| Nix package-only, user profile, Home Manager and temporary `nix run` | #927/#928 own four distinct installation modes; system service trust requires separate administrator integration | #931 owns the actual installation owner's update/rollback contract; #932 qualifies each mode |

Nix-on-Arch is an additional installation mode and cannot satisfy a native pacman
row. Store immutability,
Nix build sandboxing and application command confinement are distinct: #930
owns Nix development and daemon authority inside the application boundary.
Nix generation rollback does not roll back the application's mutable data or
vault. A profile symlink or store hash does not establish launcher authority.

Passing on one environment does not qualify another architecture, installation
mode, desktop, display server, or service provider. Installed functional cases
may run under emulation; native desktop, applied-security and performance rows
require native execution. Unit fixtures and protocol-class tests establish
adapter behavior. Protocol equivalence can support the named representative's
shared cases, but a compositor, portal or session difference retains its own
native cases and implementing issue. Missing test capacity leaves a required
row unverified; it does not narrow the support contract.

| Compatibility concern | Contract owner |
|-----------------------|----------------|
| Runtime ABI and dependency closure across distro families | [#731](https://github.com/paintedwolf-ai/paintedwolf-code/issues/731) |
| Native capability facts and adapter selection | [#732](https://github.com/paintedwolf-ai/paintedwolf-code/issues/732) |
| Session services and equivalent providers without a systemd requirement | [#733](https://github.com/paintedwolf-ai/paintedwolf-code/issues/733) |
| Portal and compositor interoperability | [#734](https://github.com/paintedwolf-ai/paintedwolf-code/issues/734) |
| Package installation identity and signing | [#758](https://github.com/paintedwolf-ai/paintedwolf-code/issues/758) |
| Package repositories and update notices | [#759](https://github.com/paintedwolf-ai/paintedwolf-code/issues/759) |
| Package-installed CLI and desktop launchers | [#736](https://github.com/paintedwolf-ai/paintedwolf-code/issues/736) |
| Native pacman packages, systemd/OpenRC integration and delivery | [#940](https://github.com/paintedwolf-ai/paintedwolf-code/issues/940), [#941](https://github.com/paintedwolf-ai/paintedwolf-code/issues/941), [#942](https://github.com/paintedwolf-ai/paintedwolf-code/issues/942), [#943](https://github.com/paintedwolf-ai/paintedwolf-code/issues/943) |
| Nix closure, layout, system integration, development and updates | [#927](https://github.com/paintedwolf-ai/paintedwolf-code/issues/927), [#928](https://github.com/paintedwolf-ai/paintedwolf-code/issues/928), [#929](https://github.com/paintedwolf-ai/paintedwolf-code/issues/929), [#930](https://github.com/paintedwolf-ai/paintedwolf-code/issues/930), [#931](https://github.com/paintedwolf-ai/paintedwolf-code/issues/931), [#932](https://github.com/paintedwolf-ai/paintedwolf-code/issues/932) |
| Signed Nix binary-cache delivery and closure retention | [#945](https://github.com/paintedwolf-ai/paintedwolf-code/issues/945) |

Candidates build on `ubuntu-24.04` and `ubuntu-24.04-arm`. The floors in
[`linux_floor.txt`](../lycaon/internal/platformfloor/linux_floor.txt) are:

- kernel 6.2, which provides Landlock ABI 3;
- glibc 2.39;
- WebKitGTK 2.44;
- GTK 3.24.41.

Preflight reads the kernel and glibc floors; the package dependencies carry the
toolkit floors. These are declared floors. The shipped binaries' symbol-version
requirements must be audited against them (#731), and each family's floor
release must pass installed qualification. A host that passes preflight is not
thereby supported. Required rows without that evidence block public release
under [#52](https://github.com/paintedwolf-ai/paintedwolf-code/issues/52).

Each qualification result binds the source commit, artifact digest, architecture,
OS and library versions, desktop/display server, security policy state, and scenario
to its evidence. Unit fixtures establish adapter contracts; native WebKitGTK
journeys establish desktop behavior; installed signed artifacts establish the
release result. A source build or cross-compile cannot substitute for the latter.

## Store authority

Each domain has one client store:

| Store responsibility | Authority |
|----------------------|-----------|
| Navigation and stage intent | Shell store |
| Window/pane preferences and live resize | Layout store |
| Project metadata and roots | Project store, hydrated from host |
| Project session inventory | Project-session store |
| Cross-project attention | Device attention projection |
| Foreground session transcript and coordination state | Session app store |
| Connection, authentication, and SSE | Shared app connection |

The foreground session store is not the authority for project metadata. A project rename or root mutation updates the project projection once; chat, sidebar, Settings, and stages read that same result.

Persisted app state contains preferences, recents, and a bounded last-view snapshot. It is a startup hint, not a durable transcript or project database. Invalid local state resets to an empty client projection while the host remains authoritative.

### Source layout

| Path under `lycaon-den/src/` | Holds |
|------------------------------|-------|
| `components/shell/` | `Shell.tsx`, `ShellColumns.tsx`, window chrome, and the shell controllers |
| `shell/` | Layout store, pane-visibility intent, stage placement and scope, window claims, resize models, and the client-state invariant audit |
| `store/` | One store per domain: app state, projects, project sessions, recents, projection store, attention, cost, settings |
| `chat/` | Session switch and caches (`session/`), transcript projection and layout (`transcript/`), stream scroll and debug (`stream/`), visual artifacts (`visual/`) |
| `files/` | The Files stage, one directory per concern ([layout](files-stage.md#code-layout)) |
| `ui/` | Presentation and publication, surface queries, minimum visible hold, height-toggle motion |
| `notices/`, `shortcuts/`, `settings/`, `contributions/` | Notice stack, keybinding resolution, the settings registry, and the generated contribution frame |
| `platform/connection/` | Boot, backend and sidecar status, health, host identity, and request connectivity |
| `platform/persistence/` | Persisted app state, its parser, backup transfer, and the preflight store |
| `platform/windows/` | Item and editor windows, window channel, chrome, and backdrop |
| `platform/scrolling/` | Scrollport motion, frames, and reveal; themed scrollbars |
| `platform/` (other) | `desktop`, `files`, `interaction`, `navigation`, `harness`, and `semantic-driver` seams to the OS, host, and harness |
| `api/` | Generated wire types and the typed client; each `http-capabilities/<capability>.ts` holds one capability's interface and implementation |
| `components/<feature>/` | Feature surfaces such as `chatview`, `transcript`, `settings`, `scan`, and `search` |
| `*.css`, `styling/` | Stylesheet entries and their fragments ([Den styling](den-styling-tailwind.md#stylesheet-inventory)) |

### Shell controllers

`Shell.tsx` composes navigation, pane placement, residency, and feature surfaces. It does not assemble chat banners, sidebar controls, project dialogs, or stage-specific request adapters. `ChatWorkspace`, `WorkspaceSidebar`, `WorkspaceStage`, `WorkspaceOverlays`, and `ProjectDialogs` receive typed data and actions for their surface; their reactive effects and local state end when the mounted surface ends. Session identity stays bound to the resident chat key, including during a pending switch.

Controllers provide distinct interaction contracts. Session navigation includes inventory, hydration, retirement, and rename fencing; workspace presentation derives the coherent project and chat scope; contributions project command facts and register command dispatch; navigation sinks connect external entry points to the same navigation actions. Each consumer declares a narrow `Pick` of the required contract. The type-only `ShellScope` describes those shared inputs without introducing another runtime store.

`StageSplitHost` measures its own element, publishes the latest observer width once per animation frame, and cancels pending publication when removed. The layout store remains the shared geometry source. Moving feature code does not change hidden-stage residency, focus registration, project preparation, or host authority.

The removal controller requests host evidence and submits the person's explicit selection. It never enumerates other projects to decide which extensions are unused. Uncertain network responses retain the operation id for retry, and a successful project deletion retires its client projections even when optional extension cleanup fails. The review dialog disables retained or unknown entries and initially selects none. Project retirement clears file buffers by project identity, including when a deleted-project event arrives before the removal response or from another window; it does not depend on the deleted project's cached root list.

A chat is retired through one call, `EntityRetire.session` (`lifecycle/entity-retire.ts`), however Den learns it is gone: a delete in this window, a `deleted` session event from another window, or `session_not_found` from a resume, reconcile, or idle prefetch. Retirement ends source views addressed by the chat and forgets everything keyed by it: notices, attention, drafts, caches, the recents row, saved transcript positions and row heights, and the cold-boot snapshot. Navigation away from an open retired chat stays with the caller. A missing chat is recognized by the `session_not_found` code, never by a bare 404.

### Projection rules

- Host resource revisions and generations fence asynchronous hydration.
- Event handlers patch only complete payloads; otherwise they mark the resource stale and refetch.
- A rapid project/session switch uses a generation token so late responses cannot paint the new scope.
- Render caches replace rows by stable identity; timestamps do not define transcript order.
- Resident hidden stages retain local view state but release polling, focus reporting, and active subscriptions. Keyboard region entry never lands in a hidden surface, and each mounted chat registers its prompt recovery actions under its own session id, so a notice's action runs only in the chat that raised it.

SSE may collapse message snapshots and sort their rendering by transcript sequence. Replay checkpoints still advance only through the fully applied prefix of the original delivery order. Retries carry their cursor through that same ordered prefix; a failed handler reconnects without skipping unapplied events or reapplying successful deliveries.

The app connection composes host attachment and handshake, project event subscription lifetime, cache reconciliation, and invalidation schedulers. Each service has its state and cleanup. The window binds all connection services together for one lifetime, and retiring that binding disconnects its backend and removes its publishers and reachability observer. A stale cleanup cannot retire a replacement binding. Boot uses the binding’s abort signal, so completing a prerequisite after teardown cannot start subscriptions or backend work. Connection entry points reject an app store from a retired binding before touching the current connection. Concurrent connection requests share discovery and cached-backend verification. Async health and host replies check the bound generation before updating caches, so a replaced backend cannot publish its old response.

Details: [Den session switch](den-session-switch.md) · [Den chat items](den-chat-items.md).

---

## Workspace model

The selected conversation is the ground of the workspace. Context surfaces (Files, Search, Security, Cost, Artifacts, Blueprints, Extensions) open beside or in place of that conversation without changing which session receives composer input.

Single and split layouts are two projections of the same stage model. A split contains the conversation plus one companion Context surface. Narrow windows may collapse the visual split while retaining the user's preferred layout.

Split order is relative to the sidebar and independent of workspace orientation. **Swap chat and context** exchanges the columns; **Mirror workspace** reflects the whole arrangement, including the sidebar and Files tree. One resolved order supplies the grid, resize direction, restore controls, and window-control clearance. Changing it preserves mounted panes, widths, drafts, scroll positions, and focus, and cancels an unfinished resize. The main window saves the preference; peer windows inherit it once and then keep their own layout.

Either split pane can be hidden from its edge control, Layout, the View menu, or its customizable keyboard toggle. One hidden-pane preference prevents both from disappearing. Hidden panes remain mounted and inert; navigation to a pane reveals it, and choosing a placement clears the hide. Explicit hiding wins over the narrow-window survivor. A single arrow restores an explicitly hidden pane; double chevrons claim room for a pane hidden by width.

Sidebar restore belongs to the adjacent visible pane. Controls sharing an edge carry **Sidebar**, **Chat**, or **Context** labels in physical order, with the sidebar outermost.

Below the width both columns need, the split shows one of them. Which one is declared, not inferred: it follows **Open at launch** (someone who opens into a split works in the stage; someone who opens into chat keeps the conversation), and **Settings › General › Too narrow for both columns** pins it. Neither column is closed: the pane the width took away keeps its state, and the seam offers the width back through the control described under [Responsive thresholds](#responsive-thresholds).

Going to a stage claims the chrome needed to use it. Automatic collapse caused by window size is distinct from a person explicitly hiding a rail; restoring a wanted rail may widen the window within the current display bounds. A claim in flight suspends the automatic decision: the viewport reports the pre-resize width until the window manager acknowledges, since deciding from it would drop a rail only to restore it a moment later. The request is recorded before the claim resolves: a layout change commits the single or split placement at once while the window widens behind it. Showing the sidebar paints the rail after the resize, but the open request is already recorded, so a second toggle reads it and hides the rail, which cancels the pending restore; Go to sidebar moves focus only if the rail actually opens.

The conversation's control shows a dot for the two states worth interrupting a hidden pane over, and its color says which: the accent tone while the host lists that session as waiting on the person (an approval or a question), and the positive tone while it holds a turn that finished after the person last read it. A running turn adds nothing, and neither does a failed turn, which is reported where the failure is. Reading the conversation clears the finished dot; the client marks the session seen only while it is genuinely readable (on screen in a focused window) and withholds that marker for the chat currently being read rather than flashing it for the round trip before the stamp lands. Explicit requests to see the conversation show it: Go to chat or composer, choosing, cycling, or starting a chat, opening its notification, and adding a selection to it. A narrow split that already shows one column offers the width control in place of a hide control.

The sidebar, the Files tree, and the split divider share one drag gesture. Dragging a pane below half its minimum width previews it hidden, releasing there hides it, and dragging back before release keeps it at its floor.

The divider sets the conversation's width in pixels, and the stage takes the rest. As the window narrows, the stage gives way first, down to one floor: the width its navigator needs beside its content. The sidebar folds, then the conversation narrows, and last the split falls back to a single column. Widening reverses the same order. That one floor is why nothing folds only to return: a stage keeps its tree for as long as it shares the host, so the column that survives the collapse is never better furnished than the column it replaces. A divider drag stops at the same floor, and Reset size restores the default conversation width.

### Responsive thresholds

A layout threshold resolves from the live box, never from preference math. Each region that changes width with the window (the split host, either split column, a browse stage, a file editor, an open tab panel) publishes the thresholds its measured content box satisfies as a band attribute, and the stylesheet selects on that band. The band is written from the same observation that reported the box, before the frame paints, so a threshold never lags the width that crossed it.

A preference may say what happens at a threshold, never where the threshold is. The split's surviving column is written on the host as a second attribute when the preference changes, so the stylesheet resolves *when* from the measured box and *which* from the declaration, and a continuous resize runs no script. Controls that depend on a band are mounted on both sides of it and revealed by the same rule: the seam facing the stage carries the hide control while both columns fit, and a double chevron below it (the same fit-collapse vocabulary the sidebar uses) which claims the window width that column needs and leaves every other pane as it is. On the stage's title bar that control is the conversation's, and it carries the same attention dot as the reopen control.

Whether the window can grow depends on its own state and the display it sits on, so the control makes the claim and reports what came back. A display with nowhere to grow (fullscreen, maximized, or already filling the work area) is answered where the claim was made: the control pushes once toward the edge that column would have returned from, and its label states the refusal, so a reader who never sees the motion still learns why nothing happened. Reduced motion drops the push and keeps the sentence. The refusal stands until the window next changes size, which is how leaving fullscreen re-arms the control. Both seam controls share one claim, so they share its answer.

Regions publish bands; anything smaller than a region (a card, a chip row, a chrome strip, a form) keeps its container query, because resolving a small subtree costs nothing. A size container re-resolves its whole subtree at every width, while a band invalidates only at the crossings. A stage nobody is looking at stops styling and laying out its contents while it sits idle.

The workspace registry records which project/session/stage contexts are on screen in each window. A split column counts only while it is legible: a hidden conversation, or the column a narrow window drops, is not published. The same on-screen fact drives seen stamps. A routed visit records only the stage it opened and the navigation it left. The origin's identity and label are resolved each time the "Back to …" action is read, so the action appears only while that origin is not visible in any window. Switching the chat inside a split therefore never produces a return to a conversation that is already beside the stage.

Each window is one client to the host, identified for the life of that window and never reused by another. Its event stream is what says the window is still there: host state a window holds rather than reads (an editing lease) is released when that client's last stream has been gone past its grace, so closing, quitting, or crashing gives the state back without the window getting a chance to say so, while a reload keeps it. Pulling a tab out builds its destination window before the drop, so a window whose gesture can no longer end (its initiator reloaded or closed) is discarded rather than left running unseen. On Linux, where Wayland gives clients no global pointer or window position, a tab that leaves its strip is carried by a native GTK drag instead (`src-tauri/src/windows/item_windows/native_drag.rs`). The shell mints a single-use token bound to the initiating window. Each Den window hit-tests its own published tab strip in its own coordinates, and only drags from this process are accepted. The tab stays with its initiator until the recipient opens it and commits the token, and the shell delivers only after the initiator has published the tab's latest draft. A recipient that cannot open the tab returns it. Where the compositor offers `xdg_toplevel_drag_v1` (GNOME 48 and later, Plasma 6), the tab's window follows the pointer once the tab leaves its strip, as on macOS (`item_windows/toplevel_drag.rs`). A release over no Den strip keeps the window where it was dropped, and Escape takes it away and leaves the tab in place. GTK3 keeps the drag's data source and each window's `xdg_toplevel` private, so the shell executable records them as they are marshalled. Elsewhere, a drop on no accepting window opens a new window where the compositor places it. On X11, Escape keeps the tab. Without the protocol (for example GNOME 46, wlroots compositors and Hyprland), Wayland reports Escape the same way as a drop over no window, so both tear the tab off. That is a platform difference from macOS. Unknown, foreign-project, replayed, or out-of-order tokens are refused, and closing either window settles its transfers. X11 uses the same path.

### Opening a workspace

A project workspace opens in one publication, including its sidebar.

The rail prepares behind the full-workspace loading cover as its project record arrives. Knowing the identity does not uncover navigation while folders, context entries, status chips, and chats are still arriving. The status chips belong to the project: trust, approval level, model, and whether cost tracking is on are project facts, read under the project's preparation group and mounted once per project, so a chat switch never remounts them. Only the cost cell follows the presented chat.

Stage and conversation columns prepare together under the selected project's preparation group, and so does the session's board with its git read, so the conversation's Git tab shows its change count on the frame the workspace paints. Each surface registers its required content synchronously; the group contains no DOM queries and cannot wait on another project's work. Once the required content or its explicit failure is renderable, the sidebar and columns publish together after a paint boundary. The cover spans the entire shell in either orientation. An opened workspace remains open; subsequent navigation exchanges the affected surface.

A workspace whose project the sidecar has not named yet opens the same way, one beat earlier. New project, open folder, and clone put the veil up at the user's commit, before the request that mints the record, labelled from the request itself. Home is not a surface between the outgoing workspace and the new one: it neither paints nor repaints while the registry learns the project, whether from the response or from the sidecar's earlier `created` event. The veil is keyed per open, so the pre-id cover and the project's own cover each mount already opaque rather than fading in over the other. Stage phases and the abandon path: [Project space](project-space.md#active-project-state).

### Submitting an idea from Home

Enter or Start on Home opens the idea as its conversation in the same reactive update that clears Home: the text, chips, mode and focus move together, and nothing on that path waits for storage, the engine or a server reply. Until the host binds a chat and admits the first turn, the conversation is a launch surface keyed by a client launch id. It shows the idea as a pending user row, and every wait, failure and recovery action for the submission, such as an offline engine, a changed file or a creation failure, appears there with the action that resolves it.

A profile-local outbox keeps each submitted idea, its attachment bytes and the editable Home composition across disconnects and relaunches. Its manifest commit both records a launch and consumes the composition revision it came from, so one composition is sent once however many windows submit it. The launch binds to the first host it reaches by store and person, and replays only there. The host side is the [Home start API](host-contract.md#home-starts): a reservation for one draft project, chat and first-prompt operation per launch, a prompt receipt fenced against Stop and replacement, and a read that settles uncertain sends. Once the first turn is admitted, the launch hands off to the bound chat through ordinary navigation and its saved text and bytes are released. Ideas still on their way are listed on Home.

### Chat list

The rail lists a project's chats in two groups. **Pinned** holds every pinned chat in the order the person set; a new pin joins the end, and pinned rows reorder by dragging within the group or with Move up and Move down in a row's menu. Dragging a row out of the list still opens the chat in its own window. **Chats** holds the first seven unpinned chats (`SIDEBAR_CHATS_CAP`) in the order chosen from the menu beside its heading: Created (the default), Last activity, or Title. The choice is device-wide app state and applies to every project. Pins never take one of the seven places. A selected chat outside both groups, such as one opened from All chats or search, is listed last so the selection stays visible without moving the rows above it.

Row order reads host facts: `pin_rank` for pins, and `created_at`, `activity_at`, or the title for the rest. Reading a chat, pinning it, or renaming it never moves it by activity, because none of those advance `activity_at` ([Session § Order](session.md#order-activity-record-changes-and-pins)). The sidebar asks for every pin plus twice the visible cap of unpinned rows (`SIDEBAR_CHATS_FETCH_LIMIT`), so a pin can fill the list before the host answers.

The list never reorders under the pointer. While the pointer is over it, or a row menu, the order menu, a drag, or an inline rename is open, held rows keep their places and take fresh content; a new chat joins the end and a chat that left the list leaves. When the pointer moves away, the list takes the host order and rows that change places travel there. The person's own changes apply at once: pinning, unpinning, moving a pin, choosing an order, and a chat they just created take their places immediately. Cycling chats with the keyboard follows the order on screen, pins first.

All chats sorts by Title, Created, or Last activity, and shows both times.

### Presentation and refresh

`ui/presentation.ts` defines preparation and publication. `ResidentSurface` composes preparation through Solid context, and `SurfaceDeck` retains section instances while their replacements prepare. Requested navigation, the candidate being prepared, and displayed content are distinct. Query records supply loading and error state; publication retains the displayed snapshot and rejects superseded candidates. A mounted surface is not automatically prepared: an interrupted first visit must still settle before it can replace the display. Diagnostic `data-presentation` and `data-presentation-pending` attributes expose the declared state to the harness; they are observations, never inputs to readiness.

Nested boundaries report content readiness before publication so the prepared group shares one paint boundary. Becoming visible does not restart acquisition: pending and active surfaces are both live. Files retains its tree during revalidation of the same workspace and roots. Project status chips retain their displayed values through same-project refreshes: a settings revision from the sidecar re-reads under the same project scope, and the previous value stays painted until the fresh one lands. Loading is never announced there; a read that fails renders its unavailable state on the chip itself.

File restoration reconstructs tab identities without joining every inactive document. The selected file joins first; after it is ready, only its immediate neighbors are warmed. Acquisition admits at most two joins, with at most one background join, so a new selection has capacity. Already-running joins and unsaved buffers retain their work. The outbox relay independently recovers pending operations even when their tabs are closed.

A validated restored checkpoint marks its existing history as preserved before remote or recovered command changes are applied. An unchanged reopen performs no checkpoint write. Native readers hold a shared store lease and read one atomically published file generation; writers additionally serialize by document. Independent documents do not share a writer queue. Capture, restore, and pruning take the exclusive store lease. Pruning runs outside request completion and skips a busy store; document lock files are operational data outside the backed-up outbox.

Files navigation publishes the requested editor as soon as its document and first viewport are ready. Tree discovery, indexing, and reveal do not block opening, switching, or closing tabs. With automatic reveal enabled, the tree follows the published file and retains its complete displayed rows until the destination is ready. Reveals use a 220 ms scroll with gentle acceleration and deceleration (`platform/scrolling/scrollport-reveal.ts`), respect reduced motion, and yield to direct input. Editor settings enable automatic reveal by default; disabling it preserves the tree position and selection during file navigation. Explicit Reveal in tree remains available from file tabs, editor content and gutters, breadcrumbs, review entries, image and file-info menus, and project path links. Directory failures settle as visible outcomes; superseded preparation cannot publish an older file.

Historical file selections use the same retained surface deck. The current editor stays painted until the first historical document publishes; later selections and comparison changes retain the displayed version until the replacement rows or an explicit error are ready. Superseded selections cannot publish, and returning to Current preserves the mounted editor.

During file navigation, the selected tab remains the command target and exposes its pending state through `aria-busy`. The retained document and its file summary keep their displayed identity. Loading adds no row to the document or changes its viewport geometry. Duplicate basenames carry distinguishing parent paths in the strip and open-file list, including accessible labels. The hidden-tab count reserves its digit width so scrolling does not resize the tab viewport.

Editor height and layout containment target `.cm-editor`. CodeMirror also copies its theme classes onto the document-level tooltip container; typography and colors can be shared, while editor geometry would give that empty container a full viewport of height.

Walk controls float by default. Dropping the grip at the editor's bottom edge docks the controls in a reserved row above its status bar; dragging away returns them to free positioning. With the grip focused, End docks and Home restores the initial floating position. The last explicit placement, including floating coordinates, is saved in device application state and restored across walks and restarts. A smaller pane clamps the restored controls into reach without overwriting the saved position. Editor settings offer a floating or docked default and a saved-location reset; changing the default also resets the saved location.

`createPresentationWaiting` supplies the shared grace period for query feedback, prepared bodies, and retained sections. Continuous pending work keeps one interval even when its internal phase changes. `createPresentationIntent` fences asynchronous UI completions; newer navigation, a scope change, or disposal invalidates earlier intent. Both snapshot publication and shell layout changes use this mechanism, so finishing an older save cannot redirect a newer selection.

| Transition | Presentation contract |
|------------|-----------------------|
| Cold open | Prepare required data and layout together. Delay waiting feedback by 300 ms (`PRESENTATION_LOADING_GRACE_MS`); a fast result does not flash a spinner or empty state. |
| Transient work | Reported work appears at once and, when it ends, stays shown as past for a fixed time measured from its end (`ui/linger.ts`): 8 s for agent activity in Files (`AGENT_LINGER_MS`), 1.6 s for a finished security full pass. Work reported again returns to live in place, so nothing queues and nothing is shown later than that time after it ended. States that ask for action leave as soon as they end, and a scope change or turning a kind of activity off drops what is shown. |
| Same-scope refresh | Retain the successful result, controls, selection, and drafts while reading. Publish the replacement together. |
| Paging | Previous and Next keep their labels, enablement, and position while a page loads; only the page bounds disable them. The range and page labels describe the rows on screen, so they change in the paint that replaces those rows, and each reserves the width of its longest value (`StableLabel`). Scroll resets when the new rows publish, not on the click. |
| Discovery | A paged tree presents one immutable host presentation and reads its rows in those coordinates. A complete successor publishes with its destination frame when the person issues a command or direct scroll input settles, never mid-gesture. Discovery in progress shows no band, count, or provisional extent ([Files stage](files-stage.md#tree)). |
| Section change | Keep the outgoing section visible until the incoming section is prepared. Retained sections reactivate without remounting. |
| Split to full-width surface | Keep the outgoing split columns, orientation, and width constraints until the replacement surface publishes. Settings and other full-width destinations collapse the split at that same publication boundary. |
| Preference reload | Keep the current preference snapshot while its writes are queued or in flight; opening Settings must not reload an older saved layout over the user's latest selection. |
| Chat switch | A chat is an address, not a scope. Files and the surfaces that read the project's checkout are keyed by the resolved workspace, and the host declares when a chat's own worktree (`session_scoped`) makes it part of the address. Following a chat that shares the project checkout confirms the displayed snapshot (`retain()`) and reloads nothing; a chat with a different worktree holds the display until its workspace is ready, then publishes once. |
| Project/client change | A query may never display another project's or client's retained result. Cross-query retention requires an explicit common scope. |
| Failure | Failure is a renderable outcome, never an empty successful inventory. Preserve usable data; offer retry and keep navigation available. |
| Idle surface | Stop acquisition and subscriptions, suppress portaled UI and shortcut/focus claims, and retain local interaction state. Activity follows the entire ancestor chain. |
| Retained surface | A surface the deck keeps mounted behind the displayed one keeps its state but registers no command handlers, so page commands reach only the surface on display. |

`store/projection-store.ts` holds bounded records by resource identity. `ui/surface-query.ts` shares them by client and domain, joins overlapping reads, revalidates activation, and fences obsolete completions. Invalidation during a read requires a trailing fresh read; a command's published result supersedes an older read. Capture the addressed record before awaiting a command so navigation cannot redirect its result. A projection read has a 30-second deadline (`PROJECTION_READ_TIMEOUT_MS`) and retains the original error for structured notice handling. The deadline settles a failed read; elapsed time never certifies that missing content is ready. Requests that cannot be canceled still cannot publish after supersession or disposal.

Required means necessary to understand or operate the visible surface. Group independent reads into one projection when the surface needs all of them (blueprint launchers and their list, scanner configuration and its catalog, a cost report and its limits, a scan summary and its findings). Optional enrichment has its own boundary: the web index does not delay provider settings, and project overview indexing does not delay the file tree or workspace. Live transcript delivery and consequential controls continue under their host contracts; optional chrome never delays an approval or invents a terminal operation result. Backend revisions retain their domain-specific meaning; there is no universal workspace revision.

Settings configuration is scoped to its project while shared device settings remain shared. `settings/settings-draft.ts` keeps the acknowledged baseline separate from local edits, so a refresh or an older save reply cannot overwrite continued typing. Use `ShowLatest` or an unkeyed presence guard for a changing projection; use stable resource identity when a different entity must remount. Do not key an editor on the response object. `ResidentPortal` makes portaled surfaces follow their containing presentation, including inertness and focus suspension.

New asynchronous surfaces register with their nearest preparation boundary using `createSurfaceQuery` or `usePresentationParticipant`. Dialog bodies use `PreparedSurface`; section navigation uses `SurfaceDeck`. Domain-specific lifecycles such as source editors and live sessions keep their existing generation and operation contracts and declare their renderable readiness. Do not add local delays, global pending counters, or DOM polling to coordinate arrival.

## Git checkout and branches

The Git tab identifies the selected repository's checkout as **Project folder** or **Chat worktree**, alongside its current branch. Changed files, staging, commits, stash, pull, and push refer to that checkout. Repository selection stays separate from branch selection; a chat worktree for one repository never labels another attached repository as isolated.

The branch control is the single entry point for switching local branches, **Create branch…**, and **Create worktree…**. Switching or creating a branch changes the project folder shared by any chats using it. Creating a worktree gives this chat a separate checkout on a named new branch, starting from the current branch's latest commit. Existing staged, unstaged, and untracked changes remain in the project folder and are not copied. Other attached repositories keep using their project folders.

Creation dialogs name the repository, starting point, destination, and uncommitted-change behavior before submission. Branch names are explicitly entered rather than exposing a session UUID as the default. Cancel and Escape close the dialog and restore focus. Pending submissions cannot run twice; a failure retains the entered name and offers correction in place.

A bound checkout shows its base branch and commit distance. **Merge into [base]…** merges committed work into the project folder and keeps the chat in its worktree. **Return to project folder…** removes the separate checkout after confirmation and keeps the branch and its commits, including unmerged commits. The host refuses removal with uncommitted changes. A missing checkout exposes the return action even when Git status cannot load. Branch switching is unavailable while the chat has a worktree; checkout read failures show a retry rather than claiming an unbound state.

## Browse chrome vs Settings stages

| Surface | Purpose |
|---------|---------|
| Browse stage | Navigate and inspect project-scoped collections and detail |
| Settings stage | Configure device or project behavior through forms and lists |
| Chat stage | Show the addressed conversation, activity, composer, and transcript controls |

Shared chrome supplies title, actions, chips, and metadata. Feature pages contribute content; they do not introduce an alternate shell hierarchy. Stages are full-bleed workspace surfaces with consistent readable insets. Visited stages remain mounted to preserve selection and scroll, but inactive stages stop live work and reconcile once when shown again.

### Merged trigger groups

A run of adjacent dropdown triggers merges into one recessed track rather than standing as separate plates ([`DenTriggerGroup`](../lycaon-den/src/components/primitives/DenTriggerGroup.tsx)). The track is the control's plate; each trigger paints only its own state inside it, divided from its neighbours by a seam instead of a gap. Search merges Filter, Recent, and Export this way.

The track borrows the segmented slider's material, not its meaning. A slider's thumb marks the chosen member and travels to it; a trigger group has no chosen member, so **nothing travels**. The raise marks whichever popup is open and leaves with it, and a trigger holding non-default choices keeps the accent it wears anywhere else: elevation is transient, hue is durable. Controls that really are one-of-N belong in the segmented control, not here.

Membership is fixed. Every member renders on every pass and disables when it has nothing to offer (Search keeps Recent in the track with no history behind it), because a segment that comes and goes changes the track's width and seam count between renders. A control whose presence is genuinely conditional stays outside the track.

The group is one Tab stop, not one per member: [Focus baseline](accessibility.md#focus--reduced-motion-baseline).

## Open, find & context

Navigation uses typed targets: a project source coordinate, a search hit identity, an evidence or artifact reference, a stage with optional return context, or an external URL approved for opening. A path-looking string becomes interactive only when the host supplied a resolvable citation or navigation reference. Den does not turn arbitrary Markdown into filesystem authority.

In-view find runs within the currently focused surface and never searches hidden application state. Global Search is a separate host-backed feature. Context menus use the same typed target as the primary click, so Reveal, Copy, Open, and Add to chat cannot disagree about what a row represents.

Details: [Source navigation](source-navigation.md) · [In-view find](den-in-view-find.md) · [Context menus](den-context-menus.md).

### Files stage

The Files stage is a host-backed editor over attached roots. Den handles editing interaction and view state; the host is authoritative for document identity, source bytes, save conflict checks, watcher reconciliation, and agent-write collision policy.

Each root overview's **Agent context** is path-scoped runtime truth, not the project-wide trust inventory. Den asks `GET /v1/projects/{id}/agent-context` for that root and path, then shows only the applicable `AGENTS.md` chain and effective project skills from that root. Project configuration → Trust reports project-wide content and provides off switches; opening a project does not ask for permission. The sidebar trust chip and the project's single Trust group tab render the same host-owned comparison and file counts. Category links open that whole group using the shared Walk Git file list. Opening Trust clears its unread indicator while preserving the comparison; background refreshes update both views together without marking changes read. See [Project trust](project-overlay.md#project-trust).

When a chat's session family has workers with their own copy of the project, Files appends a static **Workers** section after **Outside project** (`include_workers: true`). One row represents each worker workspace across rounds and workspace refreshes, starting collapsed and preserving per-chat disclosure. Rows show typed lifecycle states (**Preparing**, **Recovering**, **Try again** for disconnected drives, **Restore** for cleared workspaces, or a ready tree; full state phrases stay in tooltips and accessible names). Disclosed workspaces mark added, changed, and renamed files (with previous path tooltips) and ancestor folders containing changes, and summarize counts as `N changed` (or `N deleted` when only deletions exist) or **Changes not shown** when structured divergence is unavailable. Explicit **Restore** calls `POST /v1/sessions/{id}/worker-workspaces/{workspace_key}/restore`, shows **Restoring…** in place, and reports any unrestorable or project-substituted file counts linked to worker detail. Opening a worker file opens a read-only document (`WorkerFileTarget`) showing `<worker label> · read-only`, the file's change status, **Copy path** (`<worker label>: <display path>`), **Open worker**, and project-file actions (**Open project file**, **Add project file to chat** when the project owns the root); all mutation, external-reveal, drag-out, and worker-attachment controls are disabled. Stale or evicted worker documents keep their last bytes and show **Out of date · Reopen**, **Cleared to save space · Restore**, or **No longer available** without falling back to the project checkout.

Details: [Files stage](files-stage.md) · [Files live layer](files-live.md).

### Security stage

The stage opens on the project's findings. **Open** is what the scanners report that nobody has decided about, and **All** is everything the project has ever recorded, including what left and what it chose to ignore. Those two tabs, the filter box, one Filter control, and the overflow are the whole chrome. A run is one engine's answer for one input; it is the evidence behind a row rather than a mode, so it lives behind the overflow and behind a row's own "open the run that recorded this".

Every narrowing sits inside the one Filter control, each row carrying the count it would leave: a facet without one is a guess about what clicking it does.

The ledger's filters, ordering, and paging run in the sidecar. Den asks for a page of the project's set and shows what came back; sorting the rows it holds would rank a page and present it as a ranking of the project. Counts above the list are the project's totals and stay separate: fixed, not observed, and unverified are three different things, and Den never renders them as one "resolved" number.

Selecting rows offers the two things a person does with findings they have picked out. **Fix with agent** attaches each finding's file at its line and stages a draft; it never sends one, because a scan row is a reason to look and not consent to change the code. **Ignore** writes a decision to the project's committed `.paintedwolf/ignores.yaml` under `findings`, offering only the predicates every selected finding shares, requiring a reason, defaulting to an expiry, and showing the YAML before it lands. An export asks the sidecar to run the same query again, so a SARIF or OpenVEX document holds what the reader's filters match rather than the rows Den happened to have loaded.

Project configuration → Secrets switches between **Managed secrets** and **Ignored values** in one retained workspace. Ignored values lists declarations from `.paintedwolf/ignores.yaml`, their current status, exact bytes, reason and expiry. **Add value** writes one declaration to the chosen folder's file, a selected entry withdraws itself, and either action answers with the file's current declarations. The file stays the source of truth: it keeps its comments and its `findings` section, and **Open ignore file** reaches everything the page does not address. Contextual editor and chat actions add declarations through one review dialog. See [Ignored public values](secrets.md#ignored-public-values).

A full pass stays reachable while it runs. Findings take the stage as soon as the first scanner records any, so the empty state's progress gives way to the list; the coverage strip's full-scan control then reads how many of the pass's scanners are done and discloses every member's progress. It returns to Run full scan once the finished pass has had its minimum visible interval.

Copy about scanning never predicts a next scan, because nothing schedules one: automatic scanning is change-driven and an empty delta writes no scan record, so a scanner with no recent run has been watching a quiet tree. What a scanner's absence of findings proves comes from host-stamped facts (the coverage the scan established and whether its execution identity has moved), never from a Den inference.

Details: [Scan findings](scan-findings.md).

---

## Transcript and activity

Transcript truth is ordered by the host's immutable row order. Den materializes bounded windows, projects tool calls into universal activity spans, and virtualizes the DOM independently. Each chat scrollport has one transcript-wide virtual window. Workflow spans are row presentation metadata inside that window; they never create independent virtualizers, geometry spaces, or scroll adjustment loops.

### Row identity under streaming

One update projects host rows into display rows once, and every display row whose rendered data is unchanged comes back as the same object (`transcript-display-projection.ts`). A span whose rows all compare equal keeps its projection whole; inside a span that did change, each row compares structurally with the last build, and because a rebuilt row shares the wire objects it was built from, an unchanged row costs a few reference checks and never serializes. Row identity is what mounted components, memos, height estimates, and disclosure state key on, so a streaming reply re-renders only the rows it changed; rows the time pass adds follow the same rule.

Facts a row needs about the whole transcript are resolved once per update and read per key, never scanned per row: a row finds its own host message in a table keyed by id, the reviewable turn of each terminal assistant row comes from one pass over the display rows (`review-turns.ts`), a tool card's decision receipt compares structurally before the card re-renders, and canonical artifact placement is resolved once for the transcript and shared with the visual surfaces. The chat view hands the transcript plain rows (`plain-message-rows.ts`): the store replaces a row whole, so reading each slot is the only subscription the projection needs, and no consumer pays a proxy trap per field.

### Spacing and geometry

To tune transcript spacing, edit `CHAT_GAPS_PX` in [chat-gap-defaults.ts](../lycaon-den/src/chat/transcript/layout/chat-gap-defaults.ts). Set `aroundMessages` for the space above and below messages and `betweenItems` for adjacent activity items. Enter pixels at the default text size. The action bar sets the minimum distance beneath a message that has one. Measure from a bubble or card border, or from the line box of unboxed text. Both gaps scale with the root font size. CSS and virtual placement resolve the same rem values. The separate `partGap` spaces content inside a row.

`transcript-geometry.ts` owns column metrics and invalidation. Height-only content changes do not reread column typography. Width, fonts, text scale, and interior spacing select a measured-height generation; changing only row gaps or catalog insets retains measured interiors. Cache identities are derived from those inputs as one sampled snapshot after styles update, and include a build-time renderer fingerprint (a single digest; source files are never read in the scroll path), so spacing, card CSS, markup, bundled fonts, and dependency edits require no manual cache-version change. In development, hot updates publish the new generation after styles are installed. Persisted heights retain fractional pixels and belong to the current disclosure presentation. Hidden, animating, and font-loading rows do not publish reusable heights. Reading positions and disclosure state survive height-cache misses.

One row measurement coordinator collects mounts, mutations, disclosures, font completion, and resident reactivation. Its border-box observer delivers current sizes before paint; explicit reads share the scrollport's measure phase. A batch reads every dirty box before updating virtual sizes and publishes persistent height hints after the entire batch, so a hint cannot replace an old estimate before its correction is applied. Removed bindings and observations from another geometry generation are discarded. Resize corrections accumulate through the virtualizer and reach the physical scrollport together after the new extent is published, carrying the offset captured before layout so a native contraction clamp cannot apply the same movement twice. The applied correction remains authoritative, including native clamping, fractional movement, tail pinning, and thumb-drag ownership.

The measured transcript origin maps row coordinates into the padded scrollport. It is sampled on layout changes, never on scrolling. Each layout transaction starts at the latest captured or committed offset, including a restored position whose scroll event has not reached virtual rendering, so an earlier native event cannot undo a correction from the same frame. Markdown estimates account for tables, code blocks, lists, progress steps, and shared spacing; measured geometry remains authoritative. Navigation reveals coalesce through the scrollport's measure and render phases; a newer destination cancels an older pending reveal.

Presence is a host/presentation contract. A durable row is never withheld because its optional workflow or tool chrome is not hydrated. Live assistant content is a replacement snapshot until settlement. Tool rows—including every coordinator worker call (`task`, `instruct_worker`, `worker_cancel`, `answer_decision`, `shelve_overlay`, `wait`, `worker_history`, and historical `delegate_dispatch`)—render as ordinary Activities entries from host-presented invocation, process, visibility, and action-fact fields without binding to the live roster or carrying per-row worker navigation. Only round-starting rows (`task`, `delegate_dispatch`, and `instruct_worker` calls that started a round) update in place when the host rewrites the tool message with `worker_summary`; host-origin fallback pairs use `call_origin` to label **Worker finished** or **Worker paused**. Grounding, checkpoints, and workflow boundaries remain distinct items even when visually adjacent.

**Workers tab.** The Workers tab is the single navigation surface for workers in the chat's session family (`GET /v1/workers?scope=family`), listing direct and nested workers (`<name> · started by <parent>`) as well as failed and canceled workers, collapsed by worker record. Its tab badge shows **N need you** (active styling) for distinct family workers with a pending human checkpoint approval, or **N running** (neutral) for family workers in board states `working` or `asking`, and no badge otherwise. A row opens the worker in the session drawer.

<a id="worker-drawer"></a>
**Worker drawer.** The drawer shows one worker the way the chat shows the coordinator, in one scroll of sections in a fixed order: Summary, Task, History, Activity, Coordination, and Evidence. Each section has a title with its count and status glyph; titles pin as a stack at the top of the drawer as the reader scrolls past them, and selecting a title lands the section's first line just below that stack at any text size. Worker identity is typed: Den finds the worker by job ID, then worker record ID, then child session, and never by name ([`worker-identity.ts`](../lycaon-den/src/chat/worker/worker-identity.ts)).

- **Summary** shows the briefing of the worker's latest result (Contribution, Verification, Remaining) when summaries are on.
- **Task** shows the worker's standing brief from its record (`WorkerHistoryResponse.brief`), with the dispatch parameters. The host's preamble to the worker is model guidance and is not shown.
- **History** lists the coordinator's instructions and the worker's messages, and one entry per round from the host's `rounds` list. Each round entry carries that round's actions inside the section's margins: **Copy job ID**; **Open evidence**, when the round's grounding was audited, which reveals its Evidence entry; **Open reviewed checkpoint** on a reviewer's round; **Show in Files** (with **Uses project files** for shared-scope workers) on the round whose job holds the workspace; and the round's changed paths with **Add to chat** and, once landed, **Open merged file**. The completion envelope written for the coordinator's model is never shown.
- **Activity** draws the worker's whole child session, every round in order, with the chat's projection and the chat's row components, inside the drawer's scroll and with no composer ([Activity groups and spans](den-chat-items.md#activity-groups-and-spans)). Each brief and instruction row is a message attributed to **Coordinator**, showing what the coordinator gave that round: its instruction, else the brief the round was admitted with. A check-in the worker sends is a note or an ordinary tool row, as its catalog `chat_item` declares ([`tool-presentation.yaml`](../lycaon/config/packs/painted-wolf/platform/tools/tool-presentation.yaml)), and a decision answer is the chat's question card. Each round's accepted report is its answer, with that round's evidence.
- **Coordination** shows the worker's findings, board state, and path reservations; **Evidence** shows the citation grounding of the round last opened from History, else the latest round.

Parent rows and the Workers tab can open the drawer at a history message (by `seq`), a round (by job ID), or Evidence; the drawer lands that entry below the pinned titles and highlights it briefly.

**In view (worker places).** When a person views a read-only worker file or selects a worker folder in Files, Den reports the typed `preview` or `folder` facet with `workspace_key` and `incarnation`. The host validates membership and incarnation at prompt build, renders worker files after project editors in the agent's view context as read-only worker copies, redacts worker paths and names through `ViewContext.MapText`, and persists the snapshot on the user message so the **In view** bubble displays `<worker name> · <path>` while re-resolving live on click.

Citation presentation distinguishes agent citations from **Host-added (observed)** references. When the coordinator omits citations, the host can attach recorded sources to the unchanged answer without another model turn; Den discloses that attachment and keeps the sources inspectable. Speech that needed no citations and supplied none (`evidence_optional`) carries no evidence state; it is never shown as a checked source. A cited range opens as a range. Provisional text, in the drafts rail and rejected versions, stays plain text with its raw citation syntax and nothing navigable. Grounding describes reference traceability and provenance, not a verified answer. See [Grounding](grounding.md#evidence-grounded-prose).

### Transcript viewport coordination

Each named scrollport (chat transcript, File summary drawer, and other themed hosts) has one physical offset and one application `commit()` writer in Den. A scrollport has a frame, a viewport, and a content box, defined by `platform/scrolling/scrollport-frame-dom.ts`. The scrollbar layer gives OverlayScrollbars those existing elements, so the library never reparents component content. Its chrome stays on the frame, outside the viewport that WebKit moves on its scrolling thread. Wheel, trackpad, touch, and keyboard input scroll the viewport natively; page code never consumes or eases them, and the innermost scrollport under the pointer claims direct input. Thumb drag, track click, tail-follow, reveal, jump, restore, and tail repin route through `ScrollportMotion` (`platform/scrolling/scrollport-motion.ts`). Transcript virtualization never commits an offset itself: it asks for index reveals and reports content that moved above the reading row, and the viewport applies both through `ScrollportMotion`.

The scrollport binding composes its offset writer and press anchor with three policies: `scrollport-input.ts` arbitrates native streams and direct-input settling; `scrollport-extent.ts` owns measured geometry and retained spacer range; `scrollport-tail.ts` owns pinning and stable-tail confirmation. Each policy closes its own timers, frame work, subscriptions, and DOM resources when the binding is disposed. Transcript reader input and selection live in `chat/stream/reader-intent/`; scrollbar chrome projects native or logical geometry in `scrollbar-chrome.ts`.

Notched mouse wheels glide, and the smoothing lives below the page. Chromium and WebKitGTK animate wheel events in the engine; WebKit on macOS applies each notch at once and has no embedder switch for it, so the macOS host supplies the glide (`src-tauri/crates/wheel-glide/`). A local AppKit monitor consumes a notch over web content and replays it as pixel scroll events that WebKit scrolls exactly like trackpad input: a critically damped approach (`SPRING_RATE` 32/s, landing within about 200 ms) covering the notch's whole distance (its line delta × `PIXELS_PER_LINE` 40 px, as WebKit would have applied it), with sub-pixel remainders carried so repeated notches keep their total. Steps are paced by the display link of the screen showing the web view and positioned for the frame's presentation time, so each composited frame carries one step. A notch near an active glide's origin extends that glide and keeps its velocity; a notch elsewhere glides on its own. Trackpad, Magic Mouse, and momentum events pass through untouched; a trackpad touch, click, or key press stops a glide where it is; wheels with Control, Option, or Command held and all wheels under Reduce motion pass through unchanged. Because the page only ever sees native scrolling, key-anchored corrections and `content_shift` compose with a glide without coordination. `cargo run -p webkit-harness -- wheel-glide` drives notches through the monitor into a real `WKWebView`. At scroll-debug level 1, each finished glide logs `wheel-glide`.

| Command | When | Motion |
|---------|------|--------|
| `thumb_drag` | Custom overlay thumb | Direct `commit` each frame; cancels follow |
| `track_click` | Scrollbar track | Instant `commit` that centers the thumb at the pointer |
| `reveal` | Find, citations, approvals, Walk | `revealOffset` glide to virtual row geometry (instant under reduced motion, or when the caller asks for a jump); cancels follow |
| `jump` | Jump to latest, user send, resume | Glide (instant under reduced motion) to `tailOffsetY`; resumes following. A reader who is already following lands at once, because the pin carries a send and the chrome that follows it into view before paint, where a glide would suspend the pin and trail them |
| `restore_anchor` | Session reopen | `commit` to the saved `{rowKey, rowOffsetPx}` once its row is resident |
| `repin_tail` | Any geometry change while following, for every row kind and answer size | `commit(tailOffsetY)` before paint, to within half a device pixel. The tail is measured from the viewport's unrounded height, so chrome easing the viewport through fractional sizes keeps the latest line in place |
| `layout_compensation` | Scrollports outside the transcript that re-anchor their own layout | Restores an exact physical offset without canceling direct input; a virtualized list's row-size adjustment instead moves by its delta, as `content_shift` does; the transcript never issues it |
| `content_shift` | A row wholly above the reading offset changes size, or rows are added or removed above the reading row (older history, head eviction, regrouping) | Moves the offset and the engagement baseline by the same delta. Never cancels direct input. A thumb drag owns the absolute offset, so while one is active rows resize in place and the offset stays under the pointer |
| `tail_bound` | Offset below the painted content end with no live claim holding it | `commit(tailOffsetY)` after the tail holds still for a frame |
| `tab_inset` | Top runway added for an overlaying tab panel is withdrawn while the reader still sits inside it | `commit(0)`, only when the offset is within the retiring inset, so a reader who scrolled past it is not yanked |

A correction for content that moved is written as a **relative** scroll (`commitShift`), never as a position computed from the offset the main thread last saw. WebKit scrolls overflow on its own thread, so an absolute write replaces the thread's position with that older offset and discards the distance travelled since: measured in a `WKWebView` at 30 ms main-thread frames, an absolute correction lost 84–144 px of a trackpad gesture while the relative one landed exactly. The caller's measured offset is used for one case only, an offset the scroller can no longer hold (what a native contraction clamp leaves behind), which is then restored with the correction applied to it. Destinations (`reveal`, `jump`, `restore_anchor`, `repin_tail`, `tail_bound`, thumb drag, track click) stay absolute, because they are positions the application chose.

Application motion never uses a native smooth scroll. `behavior: "smooth"` hands the animation to WebKit's scrolling thread, and a write during it (a content shift, a clamp restore, the tail pin) leaves the page painted at one offset and hit tested at another, so hover and clicks land a row away until a later scroll brings them back together. `commit` always jumps; motion is a main-thread glide that writes each frame and yields to reader input: `ScrollportMotion.revealOffset` for a scrollport, `glideScrollLeft` for a horizontal rail. Proof: the lint rule `den/no-native-smooth-scroll` (`lycaon-den/eslint/rules/no-native-smooth-scroll.js`), and `platform/scrolling/scrollbar-visual-contract.test.ts` for stylesheets.

Scrollbar reveal follows the same split. Den owns overlay scrollbar auto-hide (`overlay-scrollbar-autohide.ts`; the library's own auto-hide is off because it reveals on every scroll event): a bar fades in for pointer movement over its host, direct input (native wheel, trackpad, touch, thumb or track gestures, scroll keys), then fades out `SCROLLBAR_IDLE_DELAY_MS` (700 ms) after input settles. Application commits (`repin_tail`, `restore_anchor`, editor scroll restore) never reveal a bar, so a transcript growing under a pinned tail keeps its scrollbar faded.

Scrollbar chrome never rides the content it scrolls. WebKit scrolls on its own thread, so chrome placed inside a scroller moves with the content until script translates it back on the next scroll event, and any main-thread delay shows as a jittering thumb. The chat transcript therefore hosts its scrollbar in `.den-chat-stream-frame`, outside the `.den-chat-stream` scroller (`attachThemedViewportScrollbar`), as the file tree and editor do. Where the engine offers a scroll timeline the handle rides the library's timeline animation over the native range; where it does not, as in macOS WebKit, `themed-scrollbars.ts` publishes the handle offset (`--os-scroll-percent`) itself, from the scroll offset it reads in the frame's shared read phase, and the vendored library's own scroll listener does not read the offset, because that read would follow CodeMirror's synchronous writes and flush layout again. The editor schedules that placement inside CodeMirror's own measure pass (`requestMeasure`), so a scroll frame lays the document out once for both; a scroll event that did not move the offset asks for no pass. The handle is sized (`--os-viewport-percent`) from live geometry whenever `ScrollportMotion` changes the retained extent (`subscribeExtent`) and whenever a scrollport reports a range change (`updateThemedViewportScrollbar`), so the thumb never waits for the library's deferred `update()`.

The project rail follows the same rule. `ShellNavRail` hosts its scrollbar in `.den-shell-nav-frame`, and its content element is the scroll extent (`extent` option): it grows to fill the rail but never shrinks below its rows, so the resize observation of it and of the viewport reports every range change without mutation probes. In the rail alone the handle sits flush with the edge (`--os-size: 8px`, no perpendicular padding), clear of the rows' 10px gutter, and its interactive area still reaches the shared 12px.

### Reading position and following

History paging follows one reader direction at a time. Layout compensation does not reverse that direction. A request captures the session view generation and its resident boundary; an obsolete response cannot mutate the replacement view. Unchanged boundaries wait for renewed reader input, and failed requests retry with bounded backoff after renewed input. The live tail remains retained while older history is read; returning to latest resolves the gap explicitly. Persistence keeps the complete bounded live tail, so saving an ordinary contiguous window does not manufacture a gap. Measured-height retention counts transcript rows, with up to four recent presentations per row; resizing one row cannot consume another row’s cache allocation. Native scrollbar geometry describes resident content and its estimates; unseen variable-height history is not a measured physical extent.

Each transcript has one reading position. While following, the scrollport is pinned to the latest message. Otherwise the position is the row under the scrollport top and the offset into it, resolved from virtual geometry and the motion controller's latest captured offset on each scroll frame, with no additional DOM read. Persisted view state per window and session stores that row key and offset (absent while following) plus user-set disclosure keys, never raw `scrollTop`, after an idle window; semantically unchanged snapshots do not rewrite app state. Reopening a session restores the position once its row is resident, loading older history when needed; when the row is gone it opens at the latest message, and reader input cancels a pending restore.

Every transcript disclosure (a tool row, its network detail, an activity span, the turn's diff group and each file in it, checkpoints, workflow feedback, grounding evidence, plans, and drafts) is identified by a key from [`transcript-disclosure-key.ts`](../lycaon-den/src/chat/transcript/presentation/transcript-disclosure-key.ts). Each surface has its own namespace, so two surfaces presenting the same record never share open state: a write's tool row and that file's row in the diff group both derive from the write's call, and opening one never opens or closes the other. The shared open state, motion holds, navigation reveals, row-height presentation, and saved view state accept only these keys. Markup and saved state are read back through the same parser, which drops any value no surface wrote.

**A disclosure that summarises the content beside it rests as a link.** Grounding evidence and the turn's diff group carry `den-transcript-disclosure-link` beside the card class. Closed, each shows a label and a trailing chevron on the text edge with no surface; the hit area is the label and its hover chip. Opening fades in the card's surface and outline and slides the label to the card inset. The header keeps one height (`--den-transcript-link-row-h`), so the label does not move vertically. `TranscriptLinkSummary` is their shared header. Cards that hold their own work, such as an activity span, stay boxed while closed.

Walk selection retains the command's tool-call identity across virtualization and disclosure changes. A collapsed ancestor receives the highlight; once its expansion settles, the selected command receives it instead. Collapsing returns the highlight to the containing card without changing the walk step or reopening disclosures. Navigation centers the visible target's summary, replacing the virtual row's coarse scroll target with the measured offset. Obsolete selections cancel their pending reveals; row remounts repaint the selection without starting another scroll.

Transcript delivery is classified from structured row kinds, not from generic DOM growth. A composer submission seated in the transcript, or the queue's Send action, resumes following and lands on the latest message once; its host echo and request completion preserve any later reader input. While following, prose, structural arrivals (activity spans, file edits, tools, progress, checkpoints, and other cards), and any other growth the reader did not cause stay pinned to the tail before paint. Hydration, remounting, task activation, and metadata-only updates do not create an arrival. Assistant prose renders all available markdown immediately, including tables and code; there is no presentation backlog, character clock, or replay ledger. A first nonempty prose delivery in the visible task may fade from readable partial opacity to full opacity over 160 ms while following the tail; reduced motion and text selection suppress that fade, and delivery fades never suspend the pin, reveal an answer's beginning, or write a scroll offset from a later frame. Entry fade is visual only: its animation end and safety timer can retire opacity classes, but neither may hold, pin, or catch up scroll. When no content or viewport geometry changes, the transcript stays at the same offset and visible row.

Following changes only on intent. The reader's own upward wheel, scroll keys, drag, touch, or thumb motion and transcript text selection stop following; scrolling back down to the tail resumes it, and downward wheel or scroll-key input at the tail resumes it when there is no remaining range to scroll. End resumes following through the transcript scroll controller and consumes the native key action. A selecting press (a mouse or pen press on transcript content, or any press once it has selected text) can release following but never resumes it, even when its drag autoscrolls to the tail. Explicit navigation stops following at once, even while the shell layout is settling or the transcript is hidden; only sampling the reading position waits for a readable layout. Pointer input clears earlier keyboard and wheel intent. Wheel and scroll-key input inside a tool output's own scrollport leaves the conversation's following state alone. Motion without reader input (layout clamps, content shifts, reveals) never changes following. Composer, dock, and checkpoint chrome change only the viewport's box: while following, the pin keeps the latest line in view as the viewport shrinks; otherwise the top stays where it is.

Opening a tool, activity, diff, checkpoint, or other disclosure holds the reading position before its first layout change. Following is retained only when the complete expansion, including automatically opened children, leaves the tail visible without moving the reader; otherwise later arrivals preserve that reading position until the reader returns to the tail, jumps to latest, or sends a message. Closing a card preserves the current follow state and never holds range past the painted tail: when a close would end past the tail, native layout clamps the offset along the painted tail in one motion. A pointer press anchors the control it pressed while the height changes its click started run (each height toggle declares its `open` or `close` direction to its scrollport), yielding whenever carrying it would push the offset past the painted tail. `ScrollportMotion` tracks `intendedOffsetY` (the target of its last application write or where direct input left it) and runs one layout correction step per frame in the measure phase: it compares press-anchor document drift and any native clamp against `intendedOffsetY`, restoring a clamped offset when a lease covers it and otherwise adopting the clamp, issuing at most one write per frame. The anchor ends when the motion settles, when the reader scrolls or types, or when the application jumps, reveals, or restores. Reveals and jumps are never blocked by a disclosure in progress. `overflow-anchor: none` stays on the transcript scrollport.

This follows the interaction model in [StackBlitz's stick-to-bottom implementation](https://github.com/stackblitz-labs/use-stick-to-bottom): content growth and shrinkage retain follow, upward user scrolling cancels it, and an explicit jump restores it. Reading-position compensation follows the [CSS scroll anchoring model](https://www.w3.org/TR/css-scroll-anchoring/). Den owns that compensation because its transcript is virtualized and must behave consistently in WebKit and Chromium.

Geometry has one correction rule. A row wholly above the reading offset carries the offset with every change to its size (first measurement or re-measurement, in either scroll direction, one animation frame at a time), so the reader sees no motion. The reading row itself grows downward, and rows below never move the reader. Row-list changes above the reading row (an older page, head eviction, regrouping) keep the reading row by key: the virtual offset follows at once, and the scrollport follows in a microtask once those rows are in the DOM, before paint, so the painted tail cannot clamp the shift. Rows are measured in the frame they change, before paint; while the reader scrolls, newly mounted rows are measured by their resize observers rather than each forcing a layout. Older history loads while the reader is within two viewports of a resident edge (`LOAD_MORE_VIEWPORTS`).

### Extent and tail

`ScrollportMotion` holds range past the painted tail only through explicit leases (`ScrollportExtent.acquire`), each carrying an owner and a `floorOffset`. The spacer height is a pure function of natural height, viewport height, and the largest live lease floor (`max(0, ceil(max(floorOffset) + clientHeight - natural))`); it never reads `scrollTop` to decide its size, and it shrinks only when an owner lowers its floor or releases its lease, so a content-height transient cannot consume held range. Exactly three owners acquire leases: `direct_input` (floor at the gesture's offset, lowered as the reader scrolls up and released when input settles), `pending_correction` (floor at a `layout_compensation` or `content_shift` target not yet covered by natural range, released once covered or settled), and `undeclared_contraction` (floor at the pre-contraction offset when layout contracts without a declaration or input, kept fixed through the settle glide and released once when the glide ends or is interrupted). The spacer is sized by the range it measurably adds, not by its height: each write compares `scrollHeight` before and after, so an extent that fills a short viewport and a layout gap beside the spacer both resolve to the exact height within three writes. Only content that absorbs the spacer, adding no range however tall it grows (CodeMirror's row-flex scroller lays it beside the document), marks that binding as unable to retain range, which then reports its real range and logs `extent-hold-unsupported` at level 1; `e2e/scrollport-range-retention.spec.ts` probes every vertical scrollport in a real chat for that property. While range is held, a wheel that would carry the reader further past the newest content is refused rather than corrected by a scroll write. While WebKit's scrolling thread is applying a wheel or touch stream, an offset write from the page, or the range growing and contracting at its end, can leave painting on one offset and hit testing on another, so every click lands a fixed distance from the pointer until the next scroll. The tail pin therefore writes nothing while a native stream is live; it lands once the stream has been quiet for 150 ms. A layout clamp under held range is put back at once, to the offset the stream left. Content can still contract at the end on its own (a virtual row measuring shorter than its estimate), so at that point an offset resting on the range end is written one pixel away and back, which re-seats the scrolling thread on the main thread's offset (WebKit ignores a same-value write). The same away-and-back write runs once more, at any offset, on the first pointer movement over the scrollport after a stream settles, in the measure phase of the next scrollport frame, so any split is re-seated before a press lands; a press is hit tested before any handler sees it. A new stream disarms it until that stream settles. `./task den:webkit:scroll` holds this in a real WKWebView. Past content height is never a term, because a spacer sized to a height the transcript no longer has is blank runway that keyboard, momentum wheel, and native reveals can all enter. Canceling application motion never withdraws the range supporting the current offset.

Transcript virtual runway is natural unmounted space only. Compound virtual rows (spans, diff rows, the diff manifest) estimate their complete collapsed presentation before measurement; persisted measured heights then refine that estimate by presentation key. A transcript image reserves its frame from the artifact's host-stamped `width` and `height` ([Visual surface](visual-surface.md#artifact-identity)), so a remounted image row lays out at its final height before the image decodes. Prose rows without a remembered height estimate from their content at the current column width (text length wrapped at the body font, plus each presented artifact at its host-stamped aspect ratio), so the scroll range and the thumb move little when they first mount. Anything that sizes a row renders when the row is created: a turn's Walk card reads the host's last answer for that turn, so a remounted row keeps one height. At scroll-debug level 1, a first measurement 24 px or more from its estimate logs `row-estimate-miss`, and a later change of 24 px or more logs `row-resize` with the parts whose heights changed (`transcript-virtualizer.ts`).

**The tail is content, never the retained extent.** `maxOffsetY()` is the widest offset the application may *address*; `tailOffsetY()` is the last offset that still shows content, with any synthetic spacer subtracted. Every "go to the bottom" path (`repin_tail`, `jump`, near-bottom and overflow tests, the `streamTailOffset` helper) resolves through the tail, and tail commits are clamped to it. A raw `scrollHeight - clientHeight` read is not the tail: while a spacer is published it overstates the bottom by the spacer's height, so a viewport pinned there sits in blank space and drops by exactly that height the moment the lease holding it is released, as a browser clamp delivered after the frame is painted.

The tail pin is a host policy (`setScrollportTailPolicy`), so it holds however and whenever the scrollport binds, including a rebind after a render replaces scrollbar chrome. The transcript's pin holds while following, unless a jump is gliding or Find is open. The scrollport reconciles it inside `notifyLayoutMutated()`, the pre-paint pass every transcript geometry change runs through, in either direction, so contraction and growth resolve in the frame that caused them. Touch and thumb gestures own the offset and suspend the pin while they last; wheel input does not, because upward wheel intent stops following before it scrolls. Upward scroll keys also release follow before native scrolling begins, so a pending geometry pass cannot pull Home or Page Up back to the tail. `ScrollportMotion` records `layout-contraction`, naming its host, from the pre-paint measure pass.

**Below the transcript is never a resting place, pinned or not.** `tail_bound` is the terminal reconcile: when the offset sits past `tailOffsetY()` and no direct input or press anchor holds it, the scrollport settles back to the painted content end (gliding down while an `undeclared_contraction` lease holds its floor and releases once at the end, or committing `tail_bound` directly when no range is held). It is armed from layout notifications, scroll samples, lease release, pending-correction reconciliation, and a timer sized to the remaining direct-input window. Because the tail is measured live from `[data-transcript-end]`, the reconcile confirms the same tail across a frame before moving anything: a row that measures short for one frame, or a transcript still mounting rows, reports a moving tail and defers instead of clamping. Confirmation runs in the scrollport's shared measure phase (`scrollport-frame.ts`), so its read shares the frame's layout with the press anchor and row measurements, and a tail that moved becomes the next baseline without a second read.

### Seams and rows

**One seam for every row.** `.den-chat-stream-body` holds exactly one child, the transcript log, and every surface that reads as stream content is a row inside it: the virtualized transcript rows, including pending sends and their time markers, then a tail of non-virtualized ones (`SessionTranscript`'s `tail` slots) for a settled turn's outcome and a pending workflow-start proposal. **A seam belongs to the row beneath it**, as `padding-top` inside that row's measured box, selected by `data-seam` on `.den-seam`. Nothing spaces rows from outside them: the virtualizer carries no gap, so a seam survives a virtual window edge, never adds to a neighbour's claim, and drops out on the transcript's first row, which carries no `data-seam`. Tail rows carry no `data-index`, so measurement skips them. A surface parked beside the rows would need its own seam, and two seams disagree at the first row, which is why an optimistic send holds the seat its host echo takes.

The classifier in `transcript-row-seams.ts` uses the visible edges of adjacent display rows. A message on either side takes the message gap. Its reserved action bar fits inside the gap beneath it. A changes card following prose in the same row uses that rule too. Other boundaries take the item gap. A day or unread marker takes the seam of the row it dates. Tail slots and worker drawer rows share the classifier.

Turn footers track turn openings independently, including pending prompts. Each opening prompt reserves its footer immediately; host confirmation replaces the prompt in place, and clock delivery fills the footer's timing fields without inserting a row. A continuation stays in the existing turn. The arrival order of a prompt and its clock cannot move the preceding footer across a turn boundary.

### Composer, dock, and resize

The composer's height follows its body through one measurement per frame (`followBodyHeight`): a change pins the shell at its rendered height, applies its mutation, and every further change in the same frame reuses that pin; the next animation frame measures the body once and eases the shell toward it on the longest motion requested. A submission clears the draft and opens its activity lane without height motion, before the pending message's first paint. The same pending-send store that places the transcript row keeps that lane present until host activity takes over; delayed admission does not insert another lane.

The composer dock is a flex sibling of the stream wrap, not a scroll-padding overlay. Composer and bottom-dock growth shrink stream `clientHeight`; notification and shell chrome may change its available box. Resizes reconcile inside the resize observation: following repins before paint; otherwise the top stays. `--chat-stream-tail-clearance` remains on `.den-chat-stream-body` for the bottom fade band.

An open chat tab panel overlays the transcript and does not resize its viewport. The panel hangs from the chip row; notification rows keep their header height but ride the overlay's lower edge, so an opening panel slides them down rather than hanging below them. Only a transcript too short to clear the panel receives a temporary top runway, added and removed through the same pre-paint reconciliation.

The session's tabs stay reachable when its conversation is not on screen. While the conversation is legible they sit in its header. When a split closes it, a narrow window drops it, or single view shows another project stage, the stage title bar carries the same tabs as icons at its trailing end, after any control that reopens a pane there, and a tab's panel opens as a popover over the stage, since no transcript sits behind it to hang from. A panel opened there belongs to that stage and session: it closes when either changes, and Escape closes it after the workers drawer. An action whose result appears in the conversation, such as reviewing a blueprint, jumping to a run, or arming a workflow on the composer, brings the conversation back first.

The worklog and a worker open in the session drawer, which belongs to the shell and not to the conversation. The split host holds one drawer layer and its stylesheet lays that layer over the column on screen: the conversation while it is legible, otherwise the stage. The drawer therefore opens from either rail without bringing the conversation back, shows the worklog or one worker at a time, keeps the open worker streaming, and closes on Escape or when the session changes. The hidden chat's view still serves the tab actions, so the stage carries the tabs only while that view holds the presented session; Settings and Home carry none.

**Window edges.** A window edge can carry controls: the buttons macOS overlays on the left, or the buttons the shell draws on Linux where the desktop's layout puts them. `components/shell/window-edges.ts` is the one place that decides which surface sits against each edge (the sidebar, the stage, the conversation, or an open session drawer), from the layout facts: sidebar side, split order, hidden panes, the narrow-band survivor and the drawer's side. Each surface reads its claims from there. A claim on drawn controls renders them in that surface; any claim marks the surface with `data-window-edge`, and `window-edge-utilities.css` holds every rule that clears the controls from that mark, under one selector. A claim held only above or only below the narrow band carries `data-narrow-hidden` or `data-narrow-only`, because the stylesheet, not the script, drops a split column. Mirroring the workspace changes only the sides in those facts. A sidebar that holds no edge has the title bar strip to itself, so its brand lockup moves up into the strip beside the collapse control. An open drawer takes the edge its column held on its side: its header starts below the title bar strip and the edge's drawn buttons stay in the strip above it.

Live resize publishes the latest pointer position once per animation frame and commits the final position atomically on release. Pane extents stay live throughout the gesture. Shared resize observation publishes the latest box per element in a reactive microtask batch before paint; the transcript viewport consumes the observed border box, including its padding, without another layout read. Changes to the virtual total share one reconciliation per animation frame; moving the mounted window within an unchanged total does not request another geometry read. Stream observers, motion, and virtualization share native offset capture on the scroll host before target rendering listeners, and a shared scrollport frame reconciles retained extent before running stream observers and publishing the latest captured offset to the virtualizer, so multiple events cannot repeatedly mount rows between layout reads. Nested tool scrolling does not update the outer sample. Geometry notifications never change following. Scroll geometry is cached only within an operation and invalidated after extent or editor writes.

### Scrollbar and editor measurement

Explicit scrollbar geometry refreshes share one pending-update queue. A host keeps its latest requested geometry while disconnected, during direct input, or under a measurement hold; reconnection and input/hold settlement wake eligible requests, and mutation observers never drain them synchronously. Each animation frame processes a stable batch and checks ownership and readiness again before updating; disposing a host cancels its pending work. Scroll listener delivery also uses a stable batch. Scroll-driven placement of scrollbar chrome reads all affected hosts before writing any of them, and direct input keeps one settle timer per scrollport and one recheck timer per host, so pointer and wheel traffic move deadlines rather than replacing timers. A retained-extent refresh measures only while a hold exists: within the natural range the platform clamps contraction itself and the clamp observer republishes the hold, so wheel input over settled content takes no layout read.

Automatic scrollbar discovery collects DOM changes without reading layout. A frame reconciles moved and removed hosts and constructs at most four new instances (`ATTACHMENTS_PER_FRAME`), yielding sooner when construction consumes its 4 ms allowance (`ATTACHMENT_FRAME_BUDGET_MS`). Idle resident surfaces retain existing instances asleep and defer new attachments until presentation; a sleeping instance wakes once for necessary repair and resumes its hold. Native overflow repair uses the library's published overflow state to select candidates, then batches dimension reads before any forced updates.

CodeMirror measures jumps beyond its rendered runway synchronously before paint. Native vertical scrolling within that runway shares the next editor measurement frame when the document and content geometry are unchanged; horizontal gaps, transformed editors, and ancestor scrolling retain synchronous measurement. Editor scrollbar dimensions are captured in CodeMirror's read phase and applied in its write phase, and the overview ruler joins the same measurement cycle, so scrollbar presentation never forces an extra layout between editor writes. Editor scroll positions are recorded from native scroll events, coordinated programmatic commits, and CodeMirror measurement phases; presence updates and file detachment reuse the snapshot instead of forcing layout. Historical document changes reconfigure the existing editor and its display compartments, retaining scrollbar bindings across versions and large-file display transitions. Editor hover follows rendered document positions and explicit gutter line numbers; read-range highlighting and restore controls do not measure screen coordinates on pointer movement. The file-tree pane publishes responsive width bands instead of invalidating its full subtree through a container query on every resize frame.

Source comparisons match lines before refining changed characters within a bounded foreground budget. Text highlights, authorship washes, and gutter cells are built for visible ranges. Equivalent comparison responses preserve editor paint; authorship changes reuse the text diff, and restore controls use the same chunks as the displayed comparison. Window and agent palettes share one cached recipe per document theme and contrast; a shared observer coalesces actual theme changes.

Filmstrip rows share in-flight loads and unpacked frame URLs by client, session, and artifact identity (`chat/visual/frame-archive-cache.ts`). Mounted readers retain their frames; released entries form an idle LRU bounded by 32 MiB of PNG bytes, 128 frames, and 12 entries, including pending loads. The first exceeded bound evicts the oldest idle entry. Deletion and session teardown revoke retained URLs and retire pending loads. Virtual row remounts reuse frames synchronously; a changed artifact never displays the previous artifact's frames while loading. Identical PNG bytes within a filmstrip share one URL and browser image cache while keeping separate step labels. Offscreen thumbnails load lazily and images request asynchronous decoding.

Transcript updates build message and tool indexes once, share the fresh projection across spans, and retain unchanged span output. A span is unchanged when its rebuilt rows compare equal structurally; the comparison stops at the first shared wire object or string, so an update never re-serializes the transcript. Shortcut labels, the dispatcher, the app menu, and the editor bridge share one resolved keymap per contribution frame, platform, and override map. File outlines are bounded per backend connection and keyed by project, session, root, path, and the server-reported analyzed SHA-256. Concurrent consumers share a request; the last canceled consumer aborts it.

### Debugging scroll

`VITE_DEN_SCROLL_DEBUG=2` or `localStorage.setItem("den:scroll-debug","2")` logs every `commit()` (with `host`, `source` including `range_end_reseat` and `pointer_reseat`, offsets, and geometry), every spacer resize as `extent-hold` (with `host`, previous and next height, contribution, natural height, viewport height, offset, `holders` naming the live lease owners `direct_input`, `pending_correction`, `undeclared_contraction`, or `none`, and `caller`), and `second-write` whenever a scrollport receives more than one application offset write in a single scrollport frame (naming `host`, `firstSource`, and `secondSource`). Level 1, on by default in `den:dev` (and included at level 2), logs `content-shift`, `virtual-shift`, `row-estimate-miss`, `row-resize`, `range-change` (the transcript's scroll range changing, which is what moves the thumb), `layout-contraction`, `offset-reversal` (an application write moving the offset against the previous application write inside one disclosure motion, naming both sources), and `natural-height-transient` (natural height spiking or dipping and returning within three frames, naming the changed or entering/leaving rows with virtual and mounted heights, and the element under the pointer).

Perf capture (`chat/stream/den-main-thread-perf.ts`) separates `loop-stall` from `loop-throttled`. The lag sampler cannot tell a busy main thread from a throttled timer, so a hidden or unfocused window reports under the second name. Treat a flat lag repeating at the sample interval as throttling, not jank. Full debug logging includes batched per-second synchronous operation counts, total duration, and maximum duration, plus a wall-clock/performance-clock anchor.

### Composer activity lane

The composer remains the addressed-session control surface while work is active. Its activity lane shows host state such as running turn, workers, parked question, approval wait, queued next turn, stop progress, or failure. The lane does not infer activity from an animated message or tool-output text. Stop, send, queue editing, and answering a parked question are separate actions with separate admission rules.

The composer's frame eases between heights instead of jumping. A draft that wraps, grows, or clears moves on a very short decelerating curve (`DRAFT_RESIZE_TIMING`, 20 ms), so a new line is open by the next keystroke, and a keystroke that keeps the line count does no motion work. The activity line moves on the transcript disclosure timeline (`HEIGHT_TOGGLE_MS`, 240 ms): it fades in once its lane is mostly open, keeps its settle before it leaves, and fades out of flow while the lane closes; activity that resumes while the line is leaving reverses it from where it is. The frame's contents ride its bottom edge, which keeps Send, Stop, and the line being typed in place while the frame moves. The frame is pinned before a change reaches layout, so the transcript gives up height along the same curve and never sees the destination early. A retargeted change starts from the current height. Notices and attachment chips land at their height directly; one that arrives while the frame is moving retargets that motion. Switching conversations, resizing the window, a hidden chat, and reduced motion land directly too.

Composer text sent while work is active joins the next-turn queue by default. The queue header's **Send** action moves its head item or linked head group into the current turn at the host's next safe boundary; it does not stop and restart the task. While that handoff is pending, the reserved queue is visibly marked as sending and its reorder, edit, link, pause, and remove controls are disabled.

Pending composer submissions choose their display surface before preparation or network work. An active session, an existing or held queue, or an earlier pending submission places the new entry directly in the queue with an admission indicator; it does not create a transcript row or move the reader to the tail. Host queue items replace matching pending entries by operation id and enable editing; rejection removes the pending entry. An idle session's first prompt retains its immediate transcript seat. Host messages remain authoritative when execution starts.

Send is replaced by **Cancel send** for as long as the reservation is outstanding. The card names what the wait is for rather than showing an indefinite "Sending": when a parked tool approval is holding the loop short of every send boundary, it says so, because answering that approval is what releases the message. Both facts are host state (the queue reservation and the pending checkpoint), not an inference from elapsed time.

A queue command that fails says so. Every refusal a person can provoke (nothing queued, a send already reserved, an edit against reserved items, a stale revision) carries its own code and copy and reaches the session's notice rail. Queue revisions increase independently per session. HTTP responses must match the current view epoch and advance its accepted revision before changing either the queue or pending transcript rows; switching away and back does not authorize an earlier response to repaint the session.

A message delivered by Send takes its transcript seat the moment Send is pressed, as the bubble the host will echo, outlined until the loop takes it. The reservation can wait on an approval for as long as the person takes to answer, and the transcript is where the person is looking, so the message is there rather than only in the popover. Once landed it is an ordinary prompt row. Cancel send withdraws the seat along with the reservation.

### Notifications

Notifications route durable or actionable conditions to the narrowest surface that can resolve them:

| Scope | Surface |
|-------|---------|
| App readiness or host failure | Application notice/critical stop |
| Project configuration | Project context or Settings |
| Session work | Composer/activity or transcript card |
| Worker approval | Parent workspace projection linked to the child worker |

Transient success belongs near the action that produced it. Persistent or blocking conditions remain visible until the host reports resolution.

Desktop notification adapters (`platform/desktop/notifications.ts`) distinguish explicit permission denial from unavailable native support or a failed permission query, and report each send as `delivered`, `inhibited` (the service accepted it while withholding banners), or `skipped` (no service received it). The macOS and Linux native adapters supply delivery, session cancellation, and activation. Linux talks to `org.freedesktop.Notifications` on the selected session bus without autolaunch, starts an installed but idle service from its service file, and binds identifiers and callbacks to the live service owner: a chat's notification replaces its predecessor, reading or settling the chat closes it, and callbacks from an earlier owner, an unknown identifier, a deleted chat, or a previous run are ignored. Service restarts drop the old identifiers and reconnect on the next request. Requests stay bounded, delivery continues when the server lacks actions, and the `desktop-entry` hint is the application identifier from the Tauri configuration (`dev.paintedwolf.code`), which names the installed desktop entry. Inhibition is read from the server's own facts (an `Inhibited` or paused property, a do-not-disturb mode, or GNOME Shell's banner setting when the shell owns the service); an unknown state is not inhibition. Native activation tokens are handed to the main GTK window before it is presented; compositor focus policy remains authoritative. The common activation payload declares which adapter owns presentation: successful Linux native activation selects the chat without a second renderer focus request; macOS and failed Linux native presentation retain one renderer focus request. Windows uses the installed plugin's delivery and permission operations.

Details: [Den notices](den-notices.md).

---

## Blueprint card and review workspace

A Blueprint card projects a workflow-bound governing file and its approval state. Den reads the Blueprint through the host, displays review status, and submits explicit approve, supersede, revoke, or start actions with the current revision. The card does not decide whether bytes changed or whether the active workflow may advance; the host binds approval to content and projects the available controls.

The review workspace may show the Blueprint, plan-review evidence, workflow phase, and related artifacts together. These remain separate facts even when composed into one review experience.

---

## Approval surfaces

All approval-shaped interactions use one shell (`components/checkpoint/ApprovalShell.tsx`): reviewed action, origin and destination, consequence/reason, primary option, additional choices, and denial.

The card leads with the one fact the host lifted from the primary gate's citations (first contact with this host; what the chat has already read), then the impact line. On an outside-root read whose target does not exist, that lead is the host's missing-path fact ("This path doesn't exist"), and the card's evidence names the resolved absolute path the host probed; the fact is human-only and never reaches the model. The drop-up renders the host's fixed slots in host order with a digit on each row, the row's coverage under its title, and a disabled rung in place with the host's note rather than absent. Each row carries the digit of its rung (1 once, 2 day, 3 chat, 4 project or device); grouped choices such as a second subject or a quiet carry none. Digits 1–4 pick that rung from anywhere on the card, never a grouped choice; Enter approves the face; Escape denies. The face's coverage and expiry sit under the action row. A pending card shows how long it has waited from one minute on, and the dock badge counts the cards waiting on the person device-wide. On Linux the shell publishes that count over the `com.canonical.Unity.LauncherEntry` protocol for `dev.paintedwolf.code.desktop` (`notifications/linux/launcher.rs`), which Plasma's task manager, Ubuntu Dock and Dash to Dock show. It answers `Query` for launchers that start later. GNOME Shell's own dash shows no counts, so there the waiting cards reach the person through notifications.

A high-risk card is marked with the band and a one-line consequence, but it takes the same single action as every other card: the face is enabled, Enter approves it, and the controls do not change. The label is reserved for actions that affect an account or a credential.

A secret card carries one extra line: the destination, and a chip naming what kind of receiver it is. The kind is a host fact (`model_provider`, `service`, `process`), and the model-provider chip takes the accent because that is the one destination that reads the credential rather than being authenticated by it.

Den renders option order, grouping, disabled state, coverage, and recommended face exactly as the host plan supplies them. It sends only the opaque selected option id or rejection. It never calculates a reusable grant.

Saved approvals list chat, project, and device authority and allow revocation. Chat approvals are grouped by chat and last until the chat is deleted. A decision chicklet and Settings operate on the same grant identity, so revoking in either place changes the next host evaluation. Above the list, Recent asks reads the local authorization ledger and shows, per reason, how many cards asked over the last week and how they were answered; where every subject in a row was one site, it offers the same durable host lease Settings can create. Counts are presentation and never change whether an ask occurs.

Completed and pending coordinator approval checkpoints appear in the `Approvals` section of their interval's activity group in main chat as compact decision rows, while pending full approval cards dock above the composer; a worker's completed and pending approvals appear the same way in the `Approvals` sections of the Activity groups in that worker's drawer, never in the parent's groups. The drawer has no dock: pending worker approval cards dock above the parent chat's composer.

Details: [Authorization](authorization.md).

---

## User rename (Den chrome)

Rename is one shared interaction over display fields. It never edits stable ids or filesystem paths implicitly. The primitive provides keyboard entry, validation, pending state, error restoration, and accessible naming; each entity supplies its host mutation and local projection update.

| Entity | Display consequence |
|--------|---------------------|
| Project/root | Sidebar, launcher, paths, and context labels update from project hydration |
| Session | Conversation title updates without changing transcript identity |
| Provider | Picker and Settings label update while provider id remains stable |
| Blueprint | Declared title/path behavior follows the Blueprint contract |

Optimistic paint is allowed only when the operation has one unambiguous rollback value. Otherwise Den waits for the host result and rehydrates.

Historical navigation follows the same rule: a requested version may be in flight, but the stage continues to paint the last settled comparison. Version bytes, diff facts, file identity, and any Walk playhead replace it in one publication.

---

## Session recovery + forgiving chat

Several actions can look like "undo", but Den keeps them visually and semantically separate:

| Action | Effect |
|--------|--------|
| Edit queued prompt | Changes a not-yet-claimed next-turn projection |
| Send queued prompt | Delivers the queue head into the current turn without canceling active work |
| Cancel send | Releases a reservation the turn has not taken yet and reopens queue editing |
| Stop | Interrupts current work and converges the session |
| Retry | Resubmits a failed operation with stable identity where supported |
| Rewind | Restores the boundary before a completed human turn |
| Git restore | Changes repository state through the git subsystem |

Rewind is offered only on eligible visible human prompts and only while the root session is idle. While a turn runs, Edit and Rewind stay in their row's toolbar but wait, and say they are available after the turn finishes; Copy keeps working. Turn state never mounts or removes row chrome, so starting or finishing a turn does not resize the transcript. Den previews affected files and conflicts before confirmation, submits the reviewed plan, and replaces affected projections after the host reports completion. Both Edit and Rewind restore the selected prompt and its attachments to the composer.

Stop does not retract persisted rows. Error does not mean user stop: the host's idle disposition distinguishes completed, user-stopped, and turn-error, and Den renders that field rather than inferring from the final assistant text. Retry does not reuse an old workflow revision without rehydration. Recovery controls belong to the message boundary they affect; their labels and confirmation copy state whether files, transcript suffix, workers, or only a queued draft will change.

### Transcript time

A chat says when things happened without stamping every row. Day labels, a clock time after a quiet hour, **New** since the person last looked, and a tail under each finished turn ("Finished 18m ago · Worked 3m 40s") are rows of their own (`components/transcript/TranscriptTimeRows.tsx`); a message's own time sits in its hover toolbar. Each settled tail stays visible. Worked time excludes waits on the person's decision. Placement: [Chat items § Time in the transcript](den-chat-items.md#time-in-the-transcript); the clock: [Session](session.md).

### Composer drafts and recall

Composer drafts are local interaction state keyed by the addressed session. Search or recall of prior work comes from host-backed results and inserts typed references; it is not merged into the draft as invisible authority.

Details: [Session](session.md#session-recovery-rewind).

---

## Settings

Settings separates device policy from project configuration. Project trust may admit only content the host can safely bound; it cannot install device authority.

### Finding a setting

`settings/settings-registry.ts` lists every individually addressable setting: a stable id, the row's label, the section and tab it lives on, an optional group, and the words people type for it. Rows render their label from the registry and carry its id as `data-setting-id`, so Crossbar and the page cannot disagree. Crossbar offers every entry as a go-to target once the query matches its label, context, or keywords.

Choosing one opens its section and requests a reveal (`settings/settings-reveal.ts`). The section's panel selects the tab, and the Settings view waits until the row is presented (mounted, and not under an inert, hidden, or aria-hidden surface), scrolls it into view, flashes it with the shared reveal flash, and focuses its primary control: the one marked `data-setting-control`, otherwise the first enabled control, otherwise the row. A request that does not land within eight seconds (`SETTING_REVEAL_TIMEOUT_MS`) lapses and leaves Settings where it opened. Host-provided lists (providers, MCP servers, trust surfaces, cache buckets) are reached through the registry entry for their list, not per item.

### Settings → Extensions

Extensions shows desired state, resolved effective units, installed packs, conflicts, validation, and project suggestions. Den submits mutations to the extension subsystem and then replaces its contribution frame. The UI does not reproduce Resolve algebra or write lockfiles itself. See [Extend](extend.md).

### Settings → MCP providers

MCP provider settings manage definitions, enablement, authentication, scopes, and consent fingerprints. A changed definition remains unavailable until the host admits the new generation. Project MCP applies when its device and project trust switches are on; it may select only device-configured loopback providers and cannot add remote endpoints or credentials. See [MCP](mcp.md) and [Project trust](project-overlay.md#project-trust).

### Settings → Security scanners

Scanner slots show installed definitions, readiness, selected engines, and rule-source status. Scan results remain project/session facts rather than Settings state.

### Settings → Cost

Cost settings choose price sources and warning/stop behavior. Den renders observational estimates and host-enforced spend conditions; it does not recompute provider billing semantics.

### Settings → General → Display

Appearance is device scope. Mode, theme choice, type scale, and layout preferences draw from the effective device contribution frame. Project content may suggest an extension but does not directly change the active theme catalog.

**Message times** shows a message's time on hover (the default) or below the bubble. Turn tails are not part of this choice: a tail anchors the turn seam and is always readable.

### Settings → General → Power

**Keep computer awake while sessions are working** defaults on (`internal/settings/power.go`). The sidecar holds one native idle-sleep lease while structured session work is active: a running session-tree turn, a host activity lease shown by the composer, a pending or running worker, or a pending or running security scan. Overlapping work shares one lease, and disabling the setting or settling the final work lease releases it. macOS uses an IOKit idle-sleep assertion; Linux uses a login manager sleep inhibitor with a close-on-exec descriptor and, where the desktop portal serves one, a session suspend inhibitor. Hosts without a usable layer report unavailable support with each layer's reason; while work is active the controller retries service availability. Losing any layer ends the lease and the controller reacquires the whole set.

The host persists this state across projects and windows; Den only reads and updates the device preference and renders native inhibition status. macOS holds an idle-system-sleep assertion, preserving explicit and lid-close sleep. Linux decides automatic suspend in two places, and the lease covers both. The login manager (systemd-logind or elogind) runs its own idle action and carries out every suspend request, so the sidecar holds a `sleep` block inhibitor there. Desktop power managers (GNOME Settings Daemon, PowerDevil, Xfce Power Manager) decide idle suspend inside the session and ask the login manager as the person's own user. Login managers older than the `block-weak` mode (systemd 256 and earlier, for example Ubuntu 24.04) let that same-user request override the block lock, so the sidecar also holds the desktop portal's `Inhibit` with only the Suspend flag, which GNOME and Plasma apply to their idle-suspend policy. When the login manager predates `block-weak` and no session suspend inhibitor is available, keep-awake reports `own_user_override` instead of claiming support. Neither layer requests the logind `idle` lock, the portal Idle flag, or the `org.freedesktop.PowerManagement` and screen-saver inhibitors: desktops treat those as display and screen-lock inhibitors. Screen locking and display sleep remain available; on login managers with `block-weak`, explicit suspend may require an operating-system override while the inhibitor is held. The inhibitor does not block shutdown or replace vault lock observers. Unsupported hosts report the capability as unavailable rather than pretending the preference has an effect.

### Type

**Text size** is a device preference that multiplies the operating-system accessibility text scale rather than overriding it, so a reader who has already set the system slider keeps it and can still ask this one app for more. The hint beside it states what the host adds: the macOS accessibility text size, a Linux desktop's text scaling factor (applied by the web view), or nothing when the desktop reports no preference. Interface and code fonts are chosen per role. Layout primitives use relative units and reflow rather than clipping fixed-height text. Contract: [Accessibility](accessibility.md#macos-text-size-signal).

### Settings → General → Updates

Automatic updates are on by default for direct-download installations. Unbundled development builds expose no updater actions, do not read or change updater preferences, and do not check published feeds. Packaged builds retain normal discovery, including Homebrew-managed installations. On Linux the installation belongs to the `.deb`, `.rpm` or pacman package: Settings shows the owning package, its version, and the channel, the check reads the feed version on the shared schedule, and an upstream release is announced without claiming that configured package repositories offer it. Package-source availability remains unknown until read-only source queries establish it; changing the feed channel does not change repositories, holds or pins. Generic upgrade commands are not presented as a route to that exact release; the app never downloads, stages, replaces, or restarts, and a download or restart request returns the structured `package_managed` refusal. A Linux build no package owns reports `unpackaged` and offers no command. The native shell checks 30 seconds after launch and every six hours, downloads eligible releases, verifies their signatures and product versions, and prepares a replacement without interrupting the workspace. Settings retains the channel, automatic-update toggle, manual check, release notes, and manual update controls. A notification announces a prepared update and points to the Settings restart action. Opening Settings is never required for automatic installation.

Preparation and activation are different operations. A prepared release installs during ordinary application quit, leaving the app closed, or at the next launch before the engine starts. An explicit restart preserves drafts, explains that running work and terminals will be interrupted, and reopens after installation. No timer, model output, or inferred idle state initiates a restart. Window close or hide alone does not install an update.

Before activation, the native shell rechecks the exact channel offer with a three-second deadline. Withdrawal or replacement invalidates it; offline checks defer installation and let normal quit proceed. Automatic rollout is 10% in the first day, 50% in the second, then everyone; a manual check bypasses rollout. Transient discovery failures retain verified staging. Disabling automatic updates cancels automatic preparation and removes permission to install at quit, while preserving manually requested downloads and the manual restart option for downloaded bytes. Homebrew manages updates for installations with cask receipts. Read-only mounts and unwritable application directories have no automatic installation capability. Preparation failures retain verified downloads. Invalid signatures or artifact contents require an explicit retry; temporary filesystem or helper-launch failures can recover automatically. Held-back releases and routine offline check failures stay in Settings without raising an update notification. Rejected feeds produce a verification notice before any installation attempt. Native failure transitions are recorded in the profile’s bounded `updates.log`, with the failure code, detail, channel, and running version; Settings also exposes the original detail.

Each installed application path has its own staging, rejection records, receipts, and activation journal under `updates/installations/<path-sha256>/`; device preferences and feed freshness remain shared. Moving an app starts an independent update namespace and leaves the old recovery record intact. Malformed ephemeral records are quarantined automatically; activation journals are preserved for recovery. If helper launch and recording its failure both fail, update controls require reopening the app to recover the committed handoff; the workspace remains usable. Full prepared-bundle hashing and signature validation happen in the helper immediately before exchange; the parent only validates the executable identity and prepares the handoff. The helper never waits for open instances while holding the launch gate; it polls for ten minutes, and a committed handoff it could not complete is finished by the surviving instance's quit or by the next launch. Every launch checks that the running version still matches the installed bundle, including concurrent launches after activation. Launch-time window preservation defers the update after 30 seconds; explicit quit/restart continues offering a choice to keep working. A failed restart releases frozen windows before the main window reconnects through normal engine startup and credential recovery. A lock or state directory that cannot be used leaves the app running with updates paused and the reason shown in Settings.

The channel pointer is signed with the generation's feed key at publication; the client verifies the signature, the pointer's channel and generation, its version, and a monotonic timestamp before reading any field, so a withdrawn or replaced pointer cannot be replayed to a device that has seen its successor, and release notes and publication dates are authenticated. The signed artifact binds the offered version. Stable channels reject prerelease versions, and the installer checks the signed executable's architecture rather than trusting the feed's platform label. Version ordering prevents downgrades. Feed availability still depends on the release origin: an origin that stops serving a newer pointer withholds updates, which the client cannot detect.

At launch, the main window appears while engine startup waits for the update decision. A failed launch-time activation remains visible in update diagnostics and releases normal startup.

Every live window preserves its pending work and releases subscriptions before the owned engine stops. Input pauses at this boundary; preservation and acknowledgement failures retry without a forced-exit timeout. The native activation helper cannot replace files until the parent has exited and the installation lease is exclusive. The previous application bundle remains available until the new engine reaches startup readiness; an application update never automatically rolls user history back.

### Settings → Advanced

Advanced surfaces expose diagnostics, local data, backup/restore, credential cleanup, and other operator controls whose consequences exceed an ordinary preference.

Backup preserves the durable product store and referenced host data, but excludes credentials and behavior-installing device control-plane configuration such as MCP connections and extension setup. Restore is staged, validates compatibility, saves a recovery copy, and immediately restarts the local backend before normal work resumes. Canceling the native backup save dialog is a neutral outcome: no success or failure message is shown. Desktop backup success is reported only after the selected file is written. Cache clearing acts only on rebuildable data. Reset and uninstall behavior are described in [Privacy](privacy.md).

---

## Reports & What's New

**Report a bug:** diagnostics remain local until the human explicitly saves and shares them. The report surface identifies what the bundle contains and excludes credentials by construction.

**What's New:** release notes are shipped content keyed by version. They are presentation, not an update decision or compatibility contract. Missing notes do not block startup.

**Third-party software:** license notices are generated from the shipped dependency inventory and presented as a local document. See [Licensing](licensing.md).

---

## Accessibility

Every shared primitive implements its focus, keyboard, screen-reader, motion, and scaling behavior. Feature pages compose those primitives rather than restating accessible behavior per component.

Hover tips are Den's own layer, never the OS `title` popup, and a tip is never a control's accessible name: [Accessibility § Hover tips](accessibility.md#hover-tips). Type scale is the composition of the macOS accessibility text size and the device Text size preference; see [Type](#type) and [Accessibility](accessibility.md#macos-text-size-signal).

Details: [Accessibility](accessibility.md) · [Keyboard shortcuts](keyboard-shortcuts.md) · [Den styling](den-styling-tailwind.md).

## Boot restore

Boot paints from bounded local hints, connects to the sidecar, then reconciles projects, the selected session, and live events. A stale snapshot may improve first paint but cannot survive contradictory host state.

When Den owns the bundled engine, boot renders host-reported semantic startup progress (`platform/connection/engine-startup.ts`) instead of guessing readiness from a deadline. Regular heartbeats keep a slow phase visibly alive. Missing heartbeats change the screen to a non-terminal `stalled` state with stop and report actions; only a structured host failure, child exit, protocol violation, or explicit stop ends the attempt. A long startup that continues to report progress also exposes stop and report actions without relabeling progress as failure.

First-run setup is a separate latch. An unavailable provider after onboarding becomes a recoverable configuration notice, not a repeated blocking wizard. See [First run](first-run.md).

## Quit

Closing the main workspace window keeps it rather than destroying it while the application can bring it back (`src-tauri/src/windows/workspace_lifecycle.rs`). On macOS it hides, and the dock reopens it. On Linux it hides while another Den window stays visible, and launcher activation or a notification restores it. Launching again activates the running GApplication (`dev.paintedwolf.code`), which presents the workspace with the launcher's activation token. Closing the last visible Linux window is a quit, including a peer window closed while the workspace is hidden: the workspace stays until the exit transaction below commits, so "Keep working" leaves it usable. The document's close handler asks the shell for the window's disposition and only destroys windows the shell does not retain.

Before explicit Quit preserves windows or stops the engine, the shared exit transaction reads the host’s structured active-work count. Active work offers **Quit** or **Keep working**; an unavailable observation also requires an explicit choice. Canceling retains the original windows, input and running work. Repeated requests share the same transaction, and a stale choice cannot approve a later request. Automatic update installation keeps its existing preservation flow.

Quitting asks the bundled engine to stop and waits for the engine's own exit rather than a timer sized independently of it. The engine's ordered shutdown is bounded (runner drain, HTTP drain, resource release, and a reserve the store keeps for its clean marker and WAL truncate) and it declares that worst case for the shell. The shell's graceful-stop wait stays above the declaration, so an ordinary quit during active work reaches a clean close instead of a hard kill; `engine_graceful_stop_exceeds_the_engine_shutdown_budget` (`src-tauri/src/sidecar/tests.rs`) pins the relation against either side drifting. An idle engine exits in milliseconds. A stop slower than a couple of seconds is recorded in the engine log with what ended it. The shell drains engine stderr through a bounded writer; each of the current and previous log files is limited to 4 MiB (`ENGINE_LOG_MAX_BYTES`) even when the sidecar runs continuously.

An unclean shutdown or unfinished integrity audit leaves a durable background audit obligation. Ordinary startup relies on SQLite transaction recovery and checks schema and recorded health without scanning historical rows. Confirmed damage stops the engine; the replacement opens the existing recovery surface before ordinary work resumes. Interrupted audits retry in the background after launch.

An engine that exits while the app runs is the shell's to answer, not the window's to discover through failing requests. The shell reaps it, records how it ended, and starts a replacement on a new port with a new bearer; every window follows `engine-state`, keeps its workspace behind a `Restarting the engine` notice, and rebinds when the replacement runs. An engine that keeps exiting stops the window with the exit and a `Try again`. [Host contract](host-contract.md#supervision) defines the states and the restart policy.

## Invariants

- One client store serves each domain; no dual project or session catalogs.
- Source-tree membership is one workspace-keyed store shared by Files mounts; components control expansion, focus, selection, and scroll only.
- Host fields and revisions drive business behavior; transcript prose does not.
- Hidden resident stages keep view state but release live work.
- Typed targets drive navigation, context menus, citations, and Add to chat.
- A detail panel is keyed on its subject's identity, never on the object a refresh replaced; a background poll or a wholesale list refresh must not tear down the field the user is editing.
- Approval options and authority are host-authored.
- Live transcript projection remains separate from durable settlement.
- Local persisted state accelerates boot but never outranks the host.

### Layout contracts

Workspace geometry lives in `src/shell/workspace-layout.ts`; list-pane size,
column width, and sorting live in `src/list/list-layout.ts`. Both commit through
`src/layout/layout-preferences.ts` and share `src/layout/resize-transaction.ts`.
The preference store persists only the main window and seeds peer windows once.
The transaction coordinator allows one active drag and rejects late callbacks
from a replaced drag. Rendering reads previews without persisting them.

### Native facilities

`src-tauri/src/lib.rs` registers commands and application lifecycle hooks. Native
implementation follows the facility that performs the operation: `app_state/`
contains device slices and shared editing persistence; `files/` contains selected
file grants and local path operations; `windows/` contains native window identity
and appearance; `notifications/` contains platform notification delivery. Backup
transfer recovery lives with `backup_transfer/`. Commands keep their explicit
module paths in the registration list, and permission/parity tests resolve those
paths directly. The command names, capabilities, and stored formats are unchanged.
