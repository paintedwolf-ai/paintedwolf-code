//! Shared request admission and selection authority around both native adapters.
use super::*;

fn options(target: PickTarget) -> PickOptions {
    PickOptions { title: "Choose location".into(), target }
}

fn seen(path: &Path) -> Option<SaveTarget> {
    Some(picked_file::observe_choice(path).expect("look at the choice"))
}

fn refuses_before_chooser(options: PickOptions) {
    assert!(select_path(options, |_| panic!("invalid request opened a native chooser")).is_err());
}

#[test]
fn malformed_requests_never_open_either_native_adapter() {
    for title in ["nul\0title".into(), "x".repeat(1025)] {
        refuses_before_chooser(PickOptions { title, target: PickTarget::Folder });
    }
    for file_name in ["", ".", "..", "../escape", "/absolute", "nul\0.txt", "directory/"] {
        refuses_before_chooser(options(PickTarget::Save { file_name: file_name.into() }));
    }
    for extension in ["", "*", "a/b", "x?", "x\0"] {
        refuses_before_chooser(options(PickTarget::File { filter: Some(PickFilter {
            name: "Files".into(), extensions: vec![extension.into()],
        }) }));
    }
    for filter in [PickFilter { name: "nul\0name".into(), extensions: vec![] },
                   PickFilter { name: "Files".into(), extensions: vec!["txt".into(); 33] },
                   PickFilter { name: "Files".into(), extensions: vec!["x".repeat(65)] }] {
        refuses_before_chooser(options(PickTarget::File { filter: Some(filter) }));
    }
}

#[test]
fn selected_object_type_defines_single_direction_and_folder_carries_no_byte_grant() {
    let root = crate::test_support::TempDir::new("shared-picker");
    let file = root.join("notes.txt");
    std::fs::write(&file, b"fixture").unwrap();
    let future = root.join("new.txt");
    let folder = select_path(options(PickTarget::Folder), |_| Ok(seen(root.path()))).unwrap();
    assert_eq!(folder, seen(root.path()).map(|choice| (choice, None)));
    let open = || options(PickTarget::File { filter: None });
    assert_eq!(select_path(open(), |_| Ok(seen(&file))).unwrap(), seen(&file).map(|choice| (choice, Some(GrantMode::Read))));
    for invalid in [root.path().to_path_buf(), future.clone(), PathBuf::from("relative")] {
        assert!(select_path(open(), |_| Ok(seen(&invalid))).is_err());
    }
    let save = || options(PickTarget::Save { file_name: "draft.txt".into() });
    for path in [&file, &future] {
        assert_eq!(select_path(save(), |_| Ok(seen(path))).unwrap(), seen(path).map(|choice| (choice, Some(GrantMode::Write))));
    }
    for invalid in [root.path().to_path_buf(), root.join("missing/new.txt"), PathBuf::from("relative")] {
        assert!(select_path(save(), |_| Ok(seen(&invalid))).is_err());
    }
    assert!(select_path(options(PickTarget::Folder), |_| Ok(seen(&file))).is_err());
}

#[test]
fn cancellation_and_native_failure_never_mint_selection_authority() {
    assert_eq!(select_path(options(PickTarget::Folder), |_| Ok(None)).unwrap(), None);
    assert_eq!(select_path(options(PickTarget::Folder), |_| Err("native refusal".into())), Err("native refusal".into()));
    let filter = PickFilter { name: "Files".into(), extensions: vec!["tar.gz".into(), "md".into()] };
    assert!(select_path(options(PickTarget::File { filter: Some(filter) }), |_| Ok(None)).is_ok());
}

#[cfg(unix)]
#[test]
fn non_utf8_picked_paths_are_refused_rather_than_altered() {
    use std::ffi::OsStr;
    use std::os::unix::ffi::OsStrExt;

    const NON_UTF8_ERR: &str = "The selected location cannot be represented as UTF-8 text";
    let root = crate::test_support::TempDir::new("non-utf8-picker");

    // A non-existent save path inside an existing UTF-8 directory passes
    // valid_selection on both Linux and macOS, proving the UTF-8 refusal directly.
    let bad_save = root.path().join(OsStr::from_bytes(b"save-\xff.txt"));
    assert_eq!(
        select_path(
            options(PickTarget::Save { file_name: "draft.txt".into() }),
            |_| Ok(seen(&bad_save)),
        ),
        Err(PathPickError::Other(NON_UTF8_ERR.into())),
    );
    assert_eq!(picked_path_text(&bad_save), Err(NON_UTF8_ERR.into()));

    // macOS APFS/HFS+ rejects creating non-UTF-8 entries on disk (EILSEQ), so
    // real-entry Folder, File, and multi-file checks run on other Unix systems.
    #[cfg(not(target_os = "macos"))]
    {
        let bad_dir = root.path().join(OsStr::from_bytes(b"dir-\xff"));
        std::fs::create_dir(&bad_dir).unwrap();
        let bad_file = root.path().join(OsStr::from_bytes(b"file-\xff.txt"));
        std::fs::write(&bad_file, b"fixture").unwrap();

        assert_eq!(
            select_path(options(PickTarget::Folder), |_| Ok(seen(&bad_dir))),
            Err(PathPickError::Other(NON_UTF8_ERR.into())),
        );
        assert_eq!(
            select_path(options(PickTarget::File { filter: None }), |_| Ok(seen(&bad_file))),
            Err(PathPickError::Other(NON_UTF8_ERR.into())),
        );
        assert_eq!(
            select_paths(
                PickMultiOptions { title: "Attach files".into(), filter: None },
                |_, _| Ok(vec![bad_file.clone()]),
            ),
            Err(NON_UTF8_ERR.into()),
        );
    }
}
