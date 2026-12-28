use super::*;

fn seed(session_id: &str) -> ComposerDocumentSeed {
    ComposerDocumentSeed {
        project_id: "project-1".into(),
        session_id: session_id.into(),
        draft: String::new(),
        attachments: Vec::new(),
    }
}

fn attachment(value: Value) -> ComposerAttachment {
    serde_json::from_value(value).unwrap()
}

#[test]
fn keeps_first_receipt_for_each_blob_in_seeds_and_mutations() {
    let payload = |id: &str, blob: &str| {
        attachment(serde_json::json!({
            "id": id, "name": "note.txt", "kind": "text", "blobId": blob,
        }))
    };
    let mut document = record_from_seed(ComposerDocumentSeed {
        attachments: vec![payload("first", "blob-a"), payload("copy", "blob-a")],
        ..seed("session-1")
    });
    merge_attachments(
        &mut document.attachments,
        vec![payload("repeat", "blob-a"), payload("second", "blob-b")],
    );
    let ids = document
        .attachments
        .iter()
        .map(|attachment| attachment.id.as_str())
        .collect::<Vec<_>>();
    assert_eq!(ids, vec!["first", "second"]);
}

#[test]
fn identity_is_project_and_session_scoped() {
    assert_ne!(
        document_key("project-1", "session-1").unwrap(),
        document_key("project-2", "session-1").unwrap()
    );
    assert_ne!(
        document_key("project-1", "session-1").unwrap(),
        document_key("project-1", "session-2").unwrap()
    );
}

#[test]
fn seed_validation_rejects_placeholder_destinations() {
    assert!(validate_seed(&ComposerDocumentSeed {
        session_id: "home/unknown".into(),
        ..seed("session-1")
    })
    .is_err());
}

#[test]
fn attachment_payload_is_bounded() {
    let oversized = (0..=MAX_ATTACHMENTS)
        .map(|index| {
            attachment(serde_json::json!({
                "id": format!("attachment-{index}"),
                "kind": "text",
                "name": "note.txt",
                "mime": "text/plain",
                "byteLength": 1
            }))
        })
        .collect::<Vec<_>>();
    assert!(validate_content("", &oversized).is_err());
}

#[test]
fn cross_project_reference_is_rejected() {
    let attachment = attachment(serde_json::json!({
        "id": "attachment-1",
        "kind": "artifact",
        "name": "Result",
        "projectId": "project-2",
        "artifactId": "artifact-1"
    }));
    assert!(validate_attachments("project-1", &[attachment]).is_err());
}

#[test]
fn video_attachment_round_trips_with_its_facts() {
    let value = serde_json::json!({
        "id": "attachment-1",
        "kind": "video",
        "name": "bug.mp4",
        "blobId": "blob-1",
        "mime": "video/mp4",
        "byteLength": 1024,
        "video": {"duration_ms": 3000, "width": 320, "height": 180}
    });
    let parsed = attachment(value.clone());
    assert!(parsed.kind == ComposerAttachmentKind::Video);
    assert_eq!(serde_json::to_value(&parsed).unwrap(), value);
}

#[test]
fn unknown_attachment_kind_is_rejected_by_the_wire_shape() {
    assert!(
        serde_json::from_value::<ComposerAttachment>(serde_json::json!({
            "id": "attachment-1",
            "kind": "unknown",
            "name": "note.txt"
        }))
        .is_err()
    );
}

#[test]
fn secret_attachment_is_value_free_and_typed() {
    let valid = attachment(serde_json::json!({
        "id": "attachment-1",
        "kind": "secret",
        "name": "API token",
        "projectId": "project-1",
        "reference": "{{paintedwolf-secret:123e4567-e89b-12d3-a456-426614174000}}",
        "scope": "chat",
        "shape": "1 character",
        "runeLength": 1
    }));
    assert!(validate_attachments("project-1", &[valid]).is_ok());

    let plaintext = attachment(serde_json::json!({
        "id": "attachment-2",
        "kind": "secret",
        "name": "API token",
        "projectId": "project-1",
        "reference": "{{paintedwolf-secret:123e4567-e89b-12d3-a456-426614174000}}",
        "scope": "chat",
        "runeLength": 1,
        "secretValue": "x"
    }));
    assert!(validate_attachments("project-1", &[plaintext]).is_err());
}
#[test]
fn secret_attachment_requires_a_namespaced_canonical_uuid() {
    for reference in [
        "{{secret:123e4567-e89b-12d3-a456-426614174000}}",
        "{{paintedwolf-secret:123E4567-e89b-12d3-a456-426614174000}}",
        "{{paintedwolf-secret:123e4567e89b12d3a456426614174000}}",
        "{{paintedwolf-secret:example}}",
        "{{paintedwolf-secret:",
    ] {
        let candidate = attachment(serde_json::json!({
            "id": "attachment-1",
            "kind": "secret",
            "name": "API token",
            "projectId": "project-1",
            "reference": reference,
            "scope": "chat",
            "shape": "4 characters",
            "runeLength": 4
        }));
        assert!(
            validate_attachments("project-1", &[candidate]).is_err(),
            "{reference}"
        );
    }
}

#[test]
fn external_references_round_trip_through_wire_json() {
    let external_file = serde_json::json!({
        "id": "ext-file-1",
        "kind": "external-file",
        "name": "deck.pptx",
        "projectId": "project-1",
        "path": "/outside/slides/deck.pptx",
        "mediaType": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
        "startLine": 3,
        "endLine": 5
    });
    let external_folder = serde_json::json!({
        "id": "ext-folder-1",
        "kind": "external-folder",
        "name": "slides",
        "projectId": "project-1",
        "path": "/outside/slides"
    });
    let parsed_file: ComposerAttachment =
        serde_json::from_str(&external_file.to_string()).unwrap();
    let parsed_folder: ComposerAttachment =
        serde_json::from_str(&external_folder.to_string()).unwrap();
    assert!(parsed_file.kind == ComposerAttachmentKind::ExternalFile);
    assert!(parsed_folder.kind == ComposerAttachmentKind::ExternalFolder);
    assert!(parsed_file.kind.is_project_reference());
    assert!(parsed_folder.kind.is_project_reference());
    assert_eq!(serde_json::to_value(&parsed_file).unwrap(), external_file);
    assert_eq!(
        serde_json::to_value(&parsed_folder).unwrap(),
        external_folder
    );
}

#[test]
fn atomic_external_document_pair_and_folder_survive_shared_restore() {
    let mut documents = HashMap::new();
    let seed_json = serde_json::json!({
        "projectId": "project-1",
        "sessionId": "session-1",
        "draft": "Review this deck",
        "attachments": []
    });
    let pair_json = serde_json::json!([
        {
            "id": "doc-1",
            "kind": "document",
            "name": "deck.pptx",
            "blobId": "a".repeat(64),
            "mime": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
            "byteLength": 505680,
            "importedCopy": true
        },
        {
            "id": "ref-1",
            "kind": "external-file",
            "name": "deck.pptx",
            "projectId": "project-1",
            "path": "/outside/deck.pptx",
            "mediaType": "application/vnd.openxmlformats-officedocument.presentationml.presentation"
        }
    ]);
    let mutated = apply_mutation_in_map(
        &mut documents,
        serde_json::from_value(seed_json.clone()).unwrap(),
        serde_json::from_value(pair_json).unwrap(),
        None,
    )
    .unwrap();
    assert_eq!(mutated.attachments.len(), 2);
    assert!(mutated.attachments[0].kind == ComposerAttachmentKind::Document);
    assert!(mutated.attachments[1].kind == ComposerAttachmentKind::ExternalFile);

    let folder_json = serde_json::json!([
        {
            "id": "folder-1",
            "kind": "external-folder",
            "name": "assets",
            "projectId": "project-1",
            "path": "/outside/assets"
        }
    ]);
    let with_folder = apply_mutation_in_map(
        &mut documents,
        serde_json::from_value(seed_json.clone()).unwrap(),
        serde_json::from_value(folder_json).unwrap(),
        None,
    )
    .unwrap();
    assert_eq!(with_folder.attachments.len(), 3);

    // Shared restore from a fresh empty seed returns the persisted pair and folder.
    let restored = resolve_document_in_map(
        &mut documents,
        serde_json::from_value(serde_json::json!({
            "projectId": "project-1",
            "sessionId": "session-1",
            "draft": "",
            "attachments": []
        }))
        .unwrap(),
    )
    .unwrap();
    assert_eq!(restored.draft, "Review this deck");
    assert_eq!(restored.attachments.len(), 3);
    let serialized = serde_json::to_value(&restored).unwrap();
    assert_eq!(serialized["attachments"][0]["kind"], "document");
    assert_eq!(serialized["attachments"][1]["kind"], "external-file");
    assert_eq!(serialized["attachments"][1]["path"], "/outside/deck.pptx");
    assert_eq!(serialized["attachments"][2]["kind"], "external-folder");
    assert_eq!(serialized["attachments"][2]["path"], "/outside/assets");
}

#[test]
fn cross_project_external_reference_refuses_pair_atomically() {
    let mut documents = HashMap::new();
    let initial = apply_mutation_in_map(
        &mut documents,
        seed("session-1"),
        vec![attachment(serde_json::json!({
            "id": "existing-1",
            "kind": "external-folder",
            "name": "ok",
            "projectId": "project-1",
            "path": "/outside/ok"
        }))],
        None,
    )
    .unwrap();
    assert_eq!(initial.attachments.len(), 1);

    let cross_project_pair = vec![
        attachment(serde_json::json!({
            "id": "doc-cross",
            "kind": "document",
            "name": "deck.pptx",
            "blobId": "b".repeat(64),
            "mime": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
            "byteLength": 512,
            "importedCopy": true
        })),
        attachment(serde_json::json!({
            "id": "ref-cross",
            "kind": "external-file",
            "name": "deck.pptx",
            "projectId": "project-2",
            "path": "/outside/deck.pptx"
        })),
    ];
    let err = apply_mutation_in_map(
        &mut documents,
        seed("session-1"),
        cross_project_pair,
        Some("Should not apply".into()),
    )
    .err()
    .expect("cross-project external-file must fail");
    assert_eq!(err, SharedComposerError::CrossProjectReference);

    let cross_folder = vec![attachment(serde_json::json!({
        "id": "folder-cross",
        "kind": "external-folder",
        "name": "other",
        "projectId": "project-2",
        "path": "/outside/other"
    }))];
    assert!(apply_mutation_in_map(&mut documents, seed("session-1"), cross_folder, None).is_err());

    let unchanged = resolve_document_in_map(&mut documents, seed("session-1")).unwrap();
    assert_eq!(unchanged.attachments.len(), 1);
    assert_eq!(unchanged.attachments[0].id, "existing-1");
    assert_eq!(unchanged.draft, "");
}

#[test]
fn external_reference_validates_absolute_path_and_line_range() {
    for valid_path in [
        "/outside/deck.pptx",
        "C:\\Users\\person\\deck.pptx",
        "D:/shared/deck.pptx",
        "\\\\fileserver\\share\\deck.pptx",
    ] {
        let candidate = attachment(serde_json::json!({
            "id": "ext-ok",
            "kind": "external-file",
            "name": "deck.pptx",
            "projectId": "project-1",
            "path": valid_path
        }));
        assert!(
            validate_attachments("project-1", &[candidate]).is_ok(),
            "{valid_path}"
        );
    }

    for invalid in [
        serde_json::json!({
            "id": "rel-file",
            "kind": "external-file",
            "name": "deck.pptx",
            "projectId": "project-1",
            "path": "relative/deck.pptx"
        }),
        serde_json::json!({
            "id": "rel-folder",
            "kind": "external-folder",
            "name": "docs",
            "projectId": "project-1",
            "path": "relative/docs"
        }),
        serde_json::json!({
            "id": "missing-path",
            "kind": "external-file",
            "name": "deck.pptx",
            "projectId": "project-1"
        }),
        serde_json::json!({
            "id": "zero-line",
            "kind": "external-file",
            "name": "notes.txt",
            "projectId": "project-1",
            "path": "/outside/notes.txt",
            "startLine": 0
        }),
        serde_json::json!({
            "id": "inverted-lines",
            "kind": "external-file",
            "name": "notes.txt",
            "projectId": "project-1",
            "path": "/outside/notes.txt",
            "startLine": 10,
            "endLine": 5
        }),
    ] {
        assert!(
            validate_attachments("project-1", &[attachment(invalid.clone())]).is_err(),
            "{invalid}"
        );
    }
}

#[test]
fn retry_deduplicates_both_halves_of_document_reference_pairs_and_folders() {
    let mut documents = HashMap::new();
    let make_external_pair = |doc_id: &str, ref_id: &str| {
        vec![
            attachment(serde_json::json!({
                "id": doc_id,
                "kind": "document",
                "name": "deck.pptx",
                "blobId": "c".repeat(64),
                "mime": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
                "byteLength": 1024,
                "importedCopy": true
            })),
            attachment(serde_json::json!({
                "id": ref_id,
                "kind": "external-file",
                "name": "deck.pptx",
                "projectId": "project-1",
                "path": "/outside/deck.pptx"
            })),
        ]
    };
    let make_path_pair = |doc_id: &str, ref_id: &str| {
        vec![
            attachment(serde_json::json!({
                "id": doc_id,
                "kind": "document",
                "name": "report.pdf",
                "blobId": "d".repeat(64),
                "mime": "application/pdf",
                "byteLength": 2048
            })),
            attachment(serde_json::json!({
                "id": ref_id,
                "kind": "path-file",
                "name": "report.pdf",
                "projectId": "project-1",
                "rootId": "root-1",
                "path": "docs/report.pdf"
            })),
        ]
    };

    apply_mutation_in_map(
        &mut documents,
        seed("session-1"),
        make_external_pair("doc-1", "ref-1"),
        None,
    )
    .unwrap();
    let after_ext_retry = apply_mutation_in_map(
        &mut documents,
        seed("session-1"),
        make_external_pair("doc-2", "ref-2"),
        None,
    )
    .unwrap();
    assert_eq!(
        after_ext_retry
            .attachments
            .iter()
            .map(|a| a.id.as_str())
            .collect::<Vec<_>>(),
        vec!["doc-1", "ref-1"]
    );

    apply_mutation_in_map(
        &mut documents,
        seed("session-1"),
        make_path_pair("pdoc-1", "pref-1"),
        None,
    )
    .unwrap();
    let after_path_retry = apply_mutation_in_map(
        &mut documents,
        seed("session-1"),
        make_path_pair("pdoc-2", "pref-2"),
        None,
    )
    .unwrap();
    assert_eq!(
        after_path_retry
            .attachments
            .iter()
            .map(|a| a.id.as_str())
            .collect::<Vec<_>>(),
        vec!["doc-1", "ref-1", "pdoc-1", "pref-1"]
    );

    // External and path folders deduplicate on retry.
    for (id1, id2, kind, extra) in [
        (
            "ef-1",
            "ef-2",
            "external-folder",
            serde_json::json!({ "path": "/outside/folder" }),
        ),
        (
            "pf-1",
            "pf-2",
            "path-folder",
            serde_json::json!({ "rootId": "root-1", "path": "src" }),
        ),
    ] {
        let mut first = serde_json::json!({
            "id": id1,
            "kind": kind,
            "name": "folder",
            "projectId": "project-1"
        });
        let mut second = serde_json::json!({
            "id": id2,
            "kind": kind,
            "name": "folder",
            "projectId": "project-1"
        });
        for (k, v) in extra.as_object().unwrap() {
            first[k] = v.clone();
            second[k] = v.clone();
        }
        apply_mutation_in_map(
            &mut documents,
            seed("session-1"),
            vec![attachment(first)],
            None,
        )
        .unwrap();
        let retried = apply_mutation_in_map(
            &mut documents,
            seed("session-1"),
            vec![attachment(second)],
            None,
        )
        .unwrap();
        assert!(retried.attachments.iter().any(|a| a.id == id1));
        assert!(!retried.attachments.iter().any(|a| a.id == id2));
    }
}

#[test]
fn deduplication_admits_distinct_same_named_paths_and_line_ranges() {
    let mut held = Vec::new();
    merge_attachments(
        &mut held,
        vec![
            attachment(serde_json::json!({
                "id": "root-a",
                "kind": "path-file",
                "name": "deck.pptx",
                "projectId": "project-1",
                "rootId": "rootA",
                "path": "deck.pptx"
            })),
            attachment(serde_json::json!({
                "id": "root-b",
                "kind": "path-file",
                "name": "deck.pptx",
                "projectId": "project-1",
                "rootId": "rootB",
                "path": "deck.pptx"
            })),
            attachment(serde_json::json!({
                "id": "dir-1",
                "kind": "path-file",
                "name": "deck.pptx",
                "projectId": "project-1",
                "rootId": "rootA",
                "path": "dir1/deck.pptx"
            })),
            attachment(serde_json::json!({
                "id": "dir-2",
                "kind": "path-file",
                "name": "deck.pptx",
                "projectId": "project-1",
                "rootId": "rootA",
                "path": "dir2/deck.pptx"
            })),
            attachment(serde_json::json!({
                "id": "ext-1",
                "kind": "external-file",
                "name": "deck.pptx",
                "projectId": "project-1",
                "path": "/ext1/deck.pptx"
            })),
            attachment(serde_json::json!({
                "id": "ext-2",
                "kind": "external-file",
                "name": "deck.pptx",
                "projectId": "project-1",
                "path": "/ext2/deck.pptx"
            })),
            attachment(serde_json::json!({
                "id": "ext-dir-1",
                "kind": "external-folder",
                "name": "docs",
                "projectId": "project-1",
                "path": "/ext1/docs"
            })),
            attachment(serde_json::json!({
                "id": "ext-dir-2",
                "kind": "external-folder",
                "name": "docs",
                "projectId": "project-1",
                "path": "/ext2/docs"
            })),
            // Line ranges on the same path are distinct from whole-file and from each other.
            attachment(serde_json::json!({
                "id": "whole",
                "kind": "external-file",
                "name": "foo.ts",
                "projectId": "project-1",
                "path": "/ext/foo.ts"
            })),
            attachment(serde_json::json!({
                "id": "range-1",
                "kind": "external-file",
                "name": "foo.ts",
                "projectId": "project-1",
                "path": "/ext/foo.ts",
                "startLine": 10,
                "endLine": 20
            })),
            attachment(serde_json::json!({
                "id": "range-2",
                "kind": "external-file",
                "name": "foo.ts",
                "projectId": "project-1",
                "path": "/ext/foo.ts",
                "startLine": 30,
                "endLine": 40
            })),
            // Duplicate of range-1 with a new ID must be deduplicated.
            attachment(serde_json::json!({
                "id": "range-1-dup",
                "kind": "external-file",
                "name": "foo.ts",
                "projectId": "project-1",
                "path": "/ext/foo.ts",
                "startLine": 10,
                "endLine": 20
            })),
        ],
    );
    let ids = held.iter().map(|a| a.id.as_str()).collect::<Vec<_>>();
    assert_eq!(
        ids,
        vec![
            "root-a",
            "root-b",
            "dir-1",
            "dir-2",
            "ext-1",
            "ext-2",
            "ext-dir-1",
            "ext-dir-2",
            "whole",
            "range-1",
            "range-2"
        ]
    );
}

#[test]
fn attachment_limit_rejects_mutation_atomically() {
    let mut documents = HashMap::new();
    let initial = (0..MAX_ATTACHMENTS)
        .map(|index| {
            attachment(serde_json::json!({
                "id": format!("ext-{index}"),
                "kind": "external-file",
                "name": format!("f-{index}.txt"),
                "projectId": "project-1",
                "path": format!("/outside/f-{index}.txt")
            }))
        })
        .collect::<Vec<_>>();
    apply_mutation_in_map(&mut documents, seed("session-1"), initial, None).unwrap();

    let overflow = vec![attachment(serde_json::json!({
        "id": "ext-overflow",
        "kind": "external-file",
        "name": "overflow.txt",
        "projectId": "project-1",
        "path": "/outside/overflow.txt"
    }))];
    assert!(apply_mutation_in_map(&mut documents, seed("session-1"), overflow, None).is_err());
    let restored = resolve_document_in_map(&mut documents, seed("session-1")).unwrap();
    assert_eq!(restored.attachments.len(), MAX_ATTACHMENTS);
}

#[test]
fn external_reference_accepts_long_absolute_paths_within_transport_budget() {
    let long_segment = "a".repeat(200);
    let long_posix = format!(
        "/{}/deck.pptx",
        (0..25)
            .map(|i| format!("dir-{i}-{long_segment}"))
            .collect::<Vec<_>>()
            .join("/")
    );
    assert!(long_posix.len() > 4096);
    let long_win = format!(
        "C:\\{}\\deck.pptx",
        (0..25)
            .map(|i| format!("dir-{i}-{long_segment}"))
            .collect::<Vec<_>>()
            .join("\\")
    );
    assert!(long_win.len() > 4096);

    let mut documents = HashMap::new();
    let pair = vec![
        attachment(serde_json::json!({
            "id": "ext-long-posix",
            "kind": "external-file",
            "name": "deck.pptx",
            "projectId": "project-1",
            "path": long_posix
        })),
        attachment(serde_json::json!({
            "id": "ext-long-win",
            "kind": "external-folder",
            "name": "slides",
            "projectId": "project-1",
            "path": long_win
        })),
    ];
    let updated = apply_mutation_in_map(&mut documents, seed("session-1"), pair, None).unwrap();
    assert_eq!(updated.attachments.len(), 2);
    let restored = resolve_document_in_map(&mut documents, seed("session-1")).unwrap();
    assert_eq!(restored.attachments.len(), 2);
    assert_eq!(
        restored.attachments[0].fields.get("path").and_then(Value::as_str),
        Some(long_posix.as_str())
    );
    assert_eq!(
        restored.attachments[1].fields.get("path").and_then(Value::as_str),
        Some(long_win.as_str())
    );
}

#[test]
fn merge_attachments_distinguishes_restored_wire_path_from_fresh_literal_at_path() {
    let mut documents = HashMap::new();
    let restored_secondary = attachment(serde_json::json!({
        "id": "restored-secondary",
        "kind": "path-file",
        "name": "notes.txt",
        "projectId": "project-1",
        "rootId": "rootB",
        "path": "@assets/notes.txt",
        "preserveWirePath": true
    }));
    let fresh_literal = attachment(serde_json::json!({
        "id": "fresh-literal",
        "kind": "path-file",
        "name": "notes.txt",
        "projectId": "project-1",
        "rootId": "rootB",
        "path": "@assets/notes.txt"
    }));
    let fresh_literal_dup = attachment(serde_json::json!({
        "id": "fresh-literal-dup",
        "kind": "path-file",
        "name": "notes.txt",
        "projectId": "project-1",
        "rootId": "rootB",
        "path": "@assets/notes.txt"
    }));
    let restored_escaped = attachment(serde_json::json!({
        "id": "restored-escaped",
        "kind": "path-file",
        "name": "notes.txt",
        "projectId": "project-1",
        "rootId": "rootB",
        "path": "./@assets/notes.txt",
        "preserveWirePath": true
    }));

    let updated = apply_mutation_in_map(
        &mut documents,
        seed("session-wire"),
        vec![
            restored_secondary,
            fresh_literal,
            fresh_literal_dup,
            restored_escaped,
        ],
        None,
    )
    .unwrap();
    let ids = updated
        .attachments
        .iter()
        .map(|a| a.id.as_str())
        .collect::<Vec<_>>();
    assert_eq!(ids, vec!["restored-secondary", "fresh-literal"]);
}

#[test]
fn clear_document_guards_expected_revision_under_lock_and_across_recreation() {
    let blob_attachment = |id: &str, blob: &str| {
        attachment(serde_json::json!({
            "id": id, "name": "note.txt", "kind": "text", "blobId": blob,
        }))
    };
    let mut documents = HashMap::new();
    let mut initial_seed = seed("session-clear-guard");
    initial_seed.draft = "approved direction".into();
    let initial = resolve_document_in_map(&mut documents, initial_seed).unwrap();
    let with_att = apply_mutation_in_map(
        &mut documents,
        seed("session-clear-guard"),
        vec![blob_attachment("att-submitted", "a")],
        None,
    )
    .unwrap();
    let submitted_rev = with_att.revision;
    assert!(submitted_rev > initial.revision);

    // Peer publishes a newer revision with a new draft and attachment.
    let key = document_key("project-1", "session-clear-guard").unwrap();
    let peer_rev = {
        let doc = documents.get_mut(&key).unwrap();
        doc.lease_client_id = Some("peer-window-b".into());
        doc.draft = "peer follow-up draft".into();
        doc.attachments = vec![blob_attachment("att-peer", "b")];
        doc.revision = next_revision();
        doc.revision
    };
    assert!(peer_rev > submitted_rev);

    // Stale expected_revision is refused without mutating draft, attachments, lease, or revision.
    let conflict = clear_document_in_map(
        &mut documents,
        "project-1",
        "session-clear-guard",
        true,
        Some(submitted_rev),
    )
    .unwrap();
    assert!(!conflict.cleared);
    assert_eq!(conflict.document.revision, peer_rev);
    let after_conflict = documents.get(&key).unwrap();
    assert_eq!(after_conflict.revision, peer_rev);
    assert_eq!(after_conflict.draft, "peer follow-up draft");
    assert_eq!(after_conflict.lease_client_id.as_deref(), Some("peer-window-b"));
    assert_eq!(after_conflict.attachments.len(), 1);
    assert_eq!(after_conflict.attachments[0].id, "att-peer");

    // Same-content later revision is still rejected when expected_revision is stale.
    let same_content_rev = {
        let doc = documents.get_mut(&key).unwrap();
        doc.draft = "approved direction".into();
        doc.attachments = vec![blob_attachment("att-submitted", "a")];
        doc.revision = next_revision();
        doc.revision
    };
    let same_conflict = clear_document_in_map(
        &mut documents,
        "project-1",
        "session-clear-guard",
        true,
        Some(submitted_rev),
    )
    .unwrap();
    assert!(!same_conflict.cleared);
    assert_eq!(documents.get(&key).unwrap().revision, same_content_rev);

    // Matching expected_revision clears draft & attachments and advances revision.
    let cleared = clear_document_in_map(
        &mut documents,
        "project-1",
        "session-clear-guard",
        true,
        Some(same_content_rev),
    )
    .unwrap();
    assert!(cleared.cleared);
    assert!(cleared.document.revision > same_content_rev);
    assert!(cleared.document.draft.is_empty());
    assert!(cleared.document.attachments.is_empty());

    // Document removal + recreation gets a strictly higher unique revision so prior revisions cannot match.
    documents.remove(&key);
    let mut recreated_seed = seed("session-clear-guard");
    recreated_seed.draft = "recreated draft".into();
    let recreated = resolve_document_in_map(&mut documents, recreated_seed).unwrap();
    assert!(recreated.revision > cleared.document.revision);
    let stale_recreate = clear_document_in_map(
        &mut documents,
        "project-1",
        "session-clear-guard",
        true,
        Some(initial.revision),
    )
    .unwrap();
    assert!(!stale_recreate.cleared);
    assert_eq!(documents.get(&key).unwrap().draft, "recreated draft");

    // Unconditional clear (expected_revision: None) clears cleanly.
    let forced = clear_document_in_map(
        &mut documents,
        "project-1",
        "session-clear-guard",
        true,
        None,
    )
    .unwrap();
    assert!(forced.cleared);
    assert!(forced.document.revision > recreated.revision);
    assert!(forced.document.draft.is_empty());
    assert!(forced.document.attachments.is_empty());
}
