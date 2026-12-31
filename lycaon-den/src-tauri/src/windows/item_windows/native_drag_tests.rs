use std::cell::RefCell;
use std::collections::HashMap;
use std::sync::Mutex;

use gtk::DragResult;

use super::{
    abandon_transfer_with, deliver_carried_tear_off_with, ready_transfer_with, settle_live_with, tears_off,
    window_destroyed_with, Delivery, ItemWindowView, LiveOutcome, Notice, Protocol, Settled, Transfers,
};

fn sample_file_view(name: &str) -> ItemWindowView {
    ItemWindowView {
        label: String::new(),
        title: name.into(),
        view_number: 2,
        kind: "file".into(),
        project_id: "proj-1".into(),
        session_id: None,
        root_id: Some("root-1".into()),
        path: Some(name.into()),
        file_id: None,
        worktree_id: None,
        branch_id: None,
        stage_id: None,
    }
}

#[test]
fn a_drop_on_no_window_tears_off_on_both_protocols() {
    assert!(tears_off(Protocol::X11, DragResult::NoTarget));
    assert!(tears_off(Protocol::Wayland, DragResult::NoTarget));
}

#[test]
fn a_wayland_cancellation_tears_off_because_the_compositor_reports_every_unreceived_drop_that_way() {
    assert!(tears_off(Protocol::Wayland, DragResult::Error));
    assert!(!tears_off(Protocol::X11, DragResult::Error));
}

#[test]
fn user_cancellation_and_other_results_keep_the_tab() {
    for protocol in [Protocol::Wayland, Protocol::X11] {
        for result in [
            DragResult::UserCancelled,
            DragResult::TimeoutExpired,
            DragResult::GrabBroken,
            DragResult::Success,
        ] {
            assert!(!tears_off(protocol, result), "{protocol:?} {result:?}");
        }
    }
}

#[test]
fn settle_live_ready_first_and_tear_off_first_complete_unlocked_with_single_notice() {
    for (ready_first, promote_ok) in [(true, true), (true, false), (false, true), (false, false)] {
        let transfers = Mutex::new(Transfers::default());
        let torn_off = Mutex::new(HashMap::new());
        let token = format!("tok-{ready_first}-{promote_ok}");
        transfers
            .lock()
            .unwrap()
            .begin(token.clone(), "main", sample_file_view("tab.rs"))
            .unwrap();

        let notices: RefCell<Vec<Notice>> = RefCell::new(Vec::new());
        let closed: RefCell<Vec<String>> = RefCell::new(Vec::new());
        let promote_calls: RefCell<usize> = RefCell::new(0);

        let deliver_cb = |tok: &str, delivery: Delivery| {
            assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked on entry to deliver");
            assert!(torn_off.try_lock().is_ok(), "TORN_OFF must be unlocked on entry to deliver");
            match delivery {
                Delivery::TearOff { view } => {
                    let pending = ItemWindowView {
                        label: "carried-win".into(),
                        view_number: 7,
                        ..view
                    };
                    let handled = deliver_carried_tear_off_with(
                        &transfers,
                        &torn_off,
                        tok,
                        |label| {
                            assert_eq!(label, "carried-win");
                            Some(pending.clone())
                        },
                        |label, promoted_view| {
                            assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked during promote");
                            assert!(torn_off.try_lock().is_ok(), "TORN_OFF must be unlocked during promote");
                            assert_eq!(label, "carried-win");
                            assert_eq!(promoted_view.label, "carried-win");
                            assert_eq!(promoted_view.view_number, 7);
                            *promote_calls.borrow_mut() += 1;
                            if promote_ok {
                                Ok(())
                            } else {
                                Err("promotion failed".into())
                            }
                        },
                        |label| {
                            assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked during close");
                            assert!(torn_off.try_lock().is_ok(), "TORN_OFF must be unlocked during close");
                            closed.borrow_mut().push(label.to_string());
                        },
                        |notice| {
                            assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked during notify");
                            assert!(torn_off.try_lock().is_ok(), "TORN_OFF must be unlocked during notify");
                            notices.borrow_mut().push(notice);
                        },
                    );
                    assert!(handled, "carried tear-off window must be handled synchronously");
                }
                Delivery::Drop { .. } => panic!("unexpected drop delivery"),
            }
        };

        if ready_first {
            ready_transfer_with(&transfers, &token, "main", deliver_cb).unwrap();
            assert!(notices.borrow().is_empty(), "ready before tear-off must not settle yet");
            settle_live_with(
                &transfers,
                &torn_off,
                &token,
                "carried-win",
                LiveOutcome::TornOff,
                |_| true,
                |label| closed.borrow_mut().push(label.to_string()),
                deliver_cb,
                |notice| notices.borrow_mut().push(notice),
            );
        } else {
            settle_live_with(
                &transfers,
                &torn_off,
                &token,
                "carried-win",
                LiveOutcome::TornOff,
                |_| true,
                |label| closed.borrow_mut().push(label.to_string()),
                deliver_cb,
                |notice| notices.borrow_mut().push(notice),
            );
            assert!(notices.borrow().is_empty(), "tear-off before ready must wait for draft");
            ready_transfer_with(&transfers, &token, "main", deliver_cb).unwrap();
        }

        assert_eq!(*promote_calls.borrow(), 1);
        let expected_settled = if promote_ok { Settled::Committed } else { Settled::Cancelled };
        let got_notices = notices.borrow();
        assert_eq!(got_notices.len(), 1, "must emit exactly one settlement notice");
        assert_eq!(got_notices[0].initiator, "main");
        assert_eq!(got_notices[0].token, token);
        assert_eq!(got_notices[0].settled, expected_settled);
        if promote_ok {
            assert!(closed.borrow().is_empty(), "successful promotion must keep carried window");
        } else {
            assert_eq!(&*closed.borrow(), &["carried-win".to_string()]);
        }
        assert!(torn_off.lock().unwrap().is_empty(), "TORN_OFF entry must be consumed");
        assert!(transfers.lock().unwrap().cancel(&token).is_none(), "settled token cannot cancel again");
        assert!(transfers.lock().unwrap().torn_off(&token, true).is_none(), "settled token cannot re-settle");
    }
}

#[test]
fn interleaving_cancel_abandon_and_window_close_during_unlocked_promote_produces_no_duplicate_notice() {
    // 1. cancel() during promote is a no-op once stage is TearingOff; promote still settles once.
    {
        let transfers = Mutex::new(Transfers::default());
        let torn_off = Mutex::new(HashMap::new());
        let token = "tok-interleave-cancel";
        transfers
            .lock()
            .unwrap()
            .begin(token.into(), "main", sample_file_view("a.rs"))
            .unwrap();
        let notices: RefCell<Vec<Notice>> = RefCell::new(Vec::new());
        ready_transfer_with(&transfers, token, "main", |_, _| panic!("unexpected early deliver")).unwrap();
        settle_live_with(
            &transfers,
            &torn_off,
            token,
            "carried-1",
            LiveOutcome::TornOff,
            |_| true,
            |_| panic!("unexpected close"),
            |tok, delivery| {
                assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked on entry to deliver");
                let Delivery::TearOff { view } = delivery else {
                    panic!("expected tear-off");
                };
                deliver_carried_tear_off_with(
                    &transfers,
                    &torn_off,
                    tok,
                    |label| Some(ItemWindowView { label: label.into(), view_number: 3, ..view.clone() }),
                    |_, _| {
                        assert!(transfers.lock().unwrap().cancel(tok).is_none());
                        Ok(())
                    },
                    |_| panic!("unexpected close"),
                    |notice| notices.borrow_mut().push(notice),
                );
            },
            |notice| notices.borrow_mut().push(notice),
        );
        let got = notices.borrow();
        assert_eq!(got.len(), 1);
        assert_eq!(got[0].settled, Settled::Committed);
    }

    // 2. abandon_transfer_with() during unlocked promote is refused (OutOfOrder) so promotion
    //    leaves one consistent result in the real registries: committed notice and promoted view.
    {
        struct RegistryCleanup(&'static str);
        impl Drop for RegistryCleanup {
            fn drop(&mut self) {
                if let Ok(mut pending) = super::super::PENDING_ITEM_WINDOW_DRAGS.lock() {
                    pending.remove(self.0);
                }
                if let Ok(mut views) = super::super::ITEM_WINDOW_VIEWS.lock() {
                    views.remove(self.0);
                }
            }
        }

        const LABEL: &str = "carried-abandon-promote-t741";
        let _cleanup = RegistryCleanup(LABEL);
        let transfers = Mutex::new(Transfers::default());
        let torn_off = Mutex::new(HashMap::new());
        let token = "tok-interleave-abandon";
        let mut start_view = sample_file_view("b.rs");
        start_view.label = String::new();
        start_view.view_number = 0;
        let pending_view = ItemWindowView {
            label: LABEL.into(),
            view_number: 4,
            ..start_view.clone()
        };
        super::super::PENDING_ITEM_WINDOW_DRAGS
            .lock()
            .unwrap()
            .insert(
                LABEL.into(),
                super::super::PendingItemWindowDrag {
                    initiator_label: "main".into(),
                    view: pending_view.clone(),
                    hovered_target: None,
                },
            );
        transfers
            .lock()
            .unwrap()
            .begin(token.into(), "main", start_view)
            .unwrap();
        let notices: RefCell<Vec<Notice>> = RefCell::new(Vec::new());
        let closed: RefCell<Vec<String>> = RefCell::new(Vec::new());
        ready_transfer_with(&transfers, token, "main", |_, _| panic!("unexpected early deliver")).unwrap();
        settle_live_with(
            &transfers,
            &torn_off,
            token,
            LABEL,
            LiveOutcome::TornOff,
            |label| super::pending_view(label).is_some(),
            |label| closed.borrow_mut().push(label.to_string()),
            |tok, delivery| {
                assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked on entry to deliver");
                assert!(matches!(delivery, Delivery::TearOff { .. }));
                let handled = deliver_carried_tear_off_with(
                    &transfers,
                    &torn_off,
                    tok,
                    super::pending_view,
                    |label, promoted_view| {
                        let abandon_err = abandon_transfer_with(
                            &transfers,
                            &torn_off,
                            tok,
                            "main",
                            |closed_label| closed.borrow_mut().push(closed_label.to_string()),
                            |notice| notices.borrow_mut().push(notice),
                        )
                        .unwrap_err();
                        assert!(abandon_err.contains("OutOfOrder"), "unexpected abandon error: {abandon_err}");
                        super::super::PENDING_ITEM_WINDOW_DRAGS
                            .lock()
                            .unwrap()
                            .remove(label);
                        super::super::ITEM_WINDOW_VIEWS
                            .lock()
                            .unwrap()
                            .insert(label.to_string(), promoted_view.clone());
                        Ok(())
                    },
                    |label| closed.borrow_mut().push(label.to_string()),
                    |notice| notices.borrow_mut().push(notice),
                );
                assert!(handled);
            },
            |notice| notices.borrow_mut().push(notice),
        );
        let got = notices.borrow();
        assert_eq!(got.len(), 1, "abandon during promote must leave exactly one settlement notice");
        assert_eq!(got[0].settled, Settled::Committed, "completed promotion must commit consistently");
        assert!(closed.borrow().is_empty(), "promoted window must not be closed");
        assert!(
            !super::super::PENDING_ITEM_WINDOW_DRAGS
                .lock()
                .unwrap()
                .contains_key(LABEL),
            "promoted window must leave PENDING_ITEM_WINDOW_DRAGS",
        );
        assert_eq!(
            super::super::ITEM_WINDOW_VIEWS.lock().unwrap().get(LABEL),
            Some(&pending_view),
            "promoted window must be registered in ITEM_WINDOW_VIEWS",
        );
        assert!(torn_off.lock().unwrap().is_empty());
    }

    // 3. window_destroyed(initiator) during unlocked promote removes token; post-promote torn_off emits nothing.
    {
        let transfers = Mutex::new(Transfers::default());
        let torn_off = Mutex::new(HashMap::new());
        let token = "tok-interleave-close";
        transfers
            .lock()
            .unwrap()
            .begin(token.into(), "main", sample_file_view("c.rs"))
            .unwrap();
        let notices: RefCell<Vec<Notice>> = RefCell::new(Vec::new());
        ready_transfer_with(&transfers, token, "main", |_, _| panic!("unexpected early deliver")).unwrap();
        settle_live_with(
            &transfers,
            &torn_off,
            token,
            "carried-3",
            LiveOutcome::TornOff,
            |_| true,
            |_| panic!("unexpected close"),
            |tok, delivery| {
                assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked on entry to deliver");
                let Delivery::TearOff { view } = delivery else {
                    panic!("expected tear-off");
                };
                deliver_carried_tear_off_with(
                    &transfers,
                    &torn_off,
                    tok,
                    |label| Some(ItemWindowView { label: label.into(), view_number: 5, ..view.clone() }),
                    |_, _| {
                        let destroyed = transfers.lock().unwrap().window_destroyed("main");
                        assert!(destroyed.is_empty(), "destroyed initiator receives no notice");
                        Ok(())
                    },
                    |_| panic!("unexpected close"),
                    |notice| notices.borrow_mut().push(notice),
                );
            },
            |notice| notices.borrow_mut().push(notice),
        );
        assert!(notices.borrow().is_empty(), "destroyed initiator must not be notified after promote");
        assert!(torn_off.lock().unwrap().is_empty());
    }

    // 4. settle_live(TornOff) after prior abandon refuses cleanly, clears TORN_OFF, and closes unlocked.
    {
        let transfers = Mutex::new(Transfers::default());
        let torn_off = Mutex::new(HashMap::new());
        let token = "tok-refused-tear-off";
        transfers
            .lock()
            .unwrap()
            .begin(token.into(), "main", sample_file_view("d.rs"))
            .unwrap();
        let _ = transfers.lock().unwrap().abandon(token, "main").unwrap();
        let closed: RefCell<Vec<String>> = RefCell::new(Vec::new());
        settle_live_with(
            &transfers,
            &torn_off,
            token,
            "carried-4",
            LiveOutcome::TornOff,
            |_| true,
            |label| {
                assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked on refusal close");
                assert!(torn_off.try_lock().is_ok(), "TORN_OFF must be unlocked on refusal close");
                closed.borrow_mut().push(label.to_string());
            },
            |_, _| panic!("refused tear-off must not deliver"),
            |_| panic!("refused tear-off must not notify"),
        );
        assert_eq!(&*closed.borrow(), &["carried-4".to_string()]);
        assert!(torn_off.lock().unwrap().is_empty());
    }

    // 5. settle_live(Reverted) releases TRANSFERS before notify.
    {
        let transfers = Mutex::new(Transfers::default());
        let torn_off = Mutex::new(HashMap::new());
        let token = "tok-reverted";
        transfers
            .lock()
            .unwrap()
            .begin(token.into(), "main", sample_file_view("e.rs"))
            .unwrap();
        let notices: RefCell<Vec<Notice>> = RefCell::new(Vec::new());
        let closed: RefCell<Vec<String>> = RefCell::new(Vec::new());
        settle_live_with(
            &transfers,
            &torn_off,
            token,
            "carried-5",
            LiveOutcome::Reverted,
            |_| true,
            |label| {
                assert!(transfers.try_lock().is_ok());
                closed.borrow_mut().push(label.to_string());
            },
            |_, _| panic!("reverted must not deliver"),
            |notice| {
                assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked during reverted notify");
                notices.borrow_mut().push(notice);
            },
        );
        assert_eq!(&*closed.borrow(), &["carried-5".to_string()]);
        assert_eq!(notices.borrow().len(), 1);
        assert_eq!(notices.borrow()[0].settled, Settled::Cancelled);
    }
}

#[test]
fn abandon_and_initiator_destroy_before_ready_clean_up_torn_off_window_and_map() {
    // 1. TornOff before ready leaves carried window in TORN_OFF; abandon closes it and clears TORN_OFF.
    {
        let transfers = Mutex::new(Transfers::default());
        let torn_off = Mutex::new(HashMap::new());
        let token = "tok-torn-off-then-abandon";
        transfers
            .lock()
            .unwrap()
            .begin(token.into(), "main", sample_file_view("abandon.rs"))
            .unwrap();
        let closed: RefCell<Vec<String>> = RefCell::new(Vec::new());
        let notices: RefCell<Vec<Notice>> = RefCell::new(Vec::new());

        settle_live_with(
            &transfers,
            &torn_off,
            token,
            "carried-abandon",
            LiveOutcome::TornOff,
            |_| true,
            |label| closed.borrow_mut().push(label.to_string()),
            |_, _| panic!("not ready yet: must wait for draft"),
            |_| panic!("not ready yet: must not notify"),
        );
        assert_eq!(torn_off.lock().unwrap().get(token).map(String::as_str), Some("carried-abandon"));

        abandon_transfer_with(
            &transfers,
            &torn_off,
            token,
            "main",
            |label| {
                assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked during abandon close");
                assert!(torn_off.try_lock().is_ok(), "TORN_OFF must be unlocked during abandon close");
                closed.borrow_mut().push(label.to_string());
            },
            |notice| {
                assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked during abandon notify");
                assert!(torn_off.try_lock().is_ok(), "TORN_OFF must be unlocked during abandon notify");
                notices.borrow_mut().push(notice);
            },
        )
        .unwrap();

        assert!(torn_off.lock().unwrap().is_empty(), "abandon must remove TORN_OFF entry");
        assert_eq!(&*closed.borrow(), &["carried-abandon".to_string()]);
        assert_eq!(notices.borrow().len(), 1);
        assert_eq!(notices.borrow()[0].settled, Settled::Cancelled);
    }

    // 2. TornOff before ready followed by initiator destruction clears TORN_OFF and closes carried window.
    {
        let transfers = Mutex::new(Transfers::default());
        let torn_off = Mutex::new(HashMap::new());
        let token = "tok-torn-off-then-destroy";
        transfers
            .lock()
            .unwrap()
            .begin(token.into(), "main", sample_file_view("destroy.rs"))
            .unwrap();
        let closed: RefCell<Vec<String>> = RefCell::new(Vec::new());
        let notices: RefCell<Vec<Notice>> = RefCell::new(Vec::new());

        settle_live_with(
            &transfers,
            &torn_off,
            token,
            "carried-destroy",
            LiveOutcome::TornOff,
            |_| true,
            |label| closed.borrow_mut().push(label.to_string()),
            |_, _| panic!("not ready yet: must wait for draft"),
            |_| panic!("not ready yet: must not notify"),
        );
        assert_eq!(torn_off.lock().unwrap().get(token).map(String::as_str), Some("carried-destroy"));

        window_destroyed_with(
            &transfers,
            &torn_off,
            "main",
            |label| {
                assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked during destroy close");
                assert!(torn_off.try_lock().is_ok(), "TORN_OFF must be unlocked during destroy close");
                closed.borrow_mut().push(label.to_string());
            },
            |notice| notices.borrow_mut().push(notice),
        );

        assert!(torn_off.lock().unwrap().is_empty(), "initiator destroy must remove TORN_OFF entry");
        assert_eq!(&*closed.borrow(), &["carried-destroy".to_string()]);
        assert!(notices.borrow().is_empty(), "destroyed initiator receives no notice");
    }
}

#[test]
fn carried_window_destroyed_before_ready_cancels_transfer_so_tab_stays() {
    let transfers = Mutex::new(Transfers::default());
    let torn_off = Mutex::new(HashMap::new());
    let token = "tok-carried-closed-before-ready";
    transfers
        .lock()
        .unwrap()
        .begin(token.into(), "main", sample_file_view("stay.rs"))
        .unwrap();
    let closed: RefCell<Vec<String>> = RefCell::new(Vec::new());
    let notices: RefCell<Vec<Notice>> = RefCell::new(Vec::new());

    settle_live_with(
        &transfers,
        &torn_off,
        token,
        "carried-early-close",
        LiveOutcome::TornOff,
        |_| true,
        |label| closed.borrow_mut().push(label.to_string()),
        |_, _| panic!("not ready yet: must wait for draft"),
        |_| panic!("not ready yet: must not notify"),
    );
    assert_eq!(
        torn_off.lock().unwrap().get(token).map(String::as_str),
        Some("carried-early-close")
    );

    window_destroyed_with(
        &transfers,
        &torn_off,
        "carried-early-close",
        |label| closed.borrow_mut().push(label.to_string()),
        |notice| {
            assert!(transfers.try_lock().is_ok(), "TRANSFERS must be unlocked during notify");
            assert!(torn_off.try_lock().is_ok(), "TORN_OFF must be unlocked during notify");
            notices.borrow_mut().push(notice);
        },
    );

    assert!(torn_off.lock().unwrap().is_empty(), "destroyed carried window must be removed from TORN_OFF");
    assert!(closed.borrow().is_empty(), "already-destroyed carried window is not closed again");
    let got = notices.borrow();
    assert_eq!(got.len(), 1, "initiator must be notified of cancellation");
    assert_eq!(got[0].initiator, "main");
    assert_eq!(got[0].token, token);
    assert_eq!(got[0].settled, Settled::Cancelled);

    // A late ready call after the carried window closed must not deliver or open a new window.
    let err = ready_transfer_with(&transfers, token, "main", |_, _| {
        panic!("cancelled transfer must not deliver or open a replacement window")
    })
    .unwrap_err();
    assert!(err.contains("UnknownToken"), "unexpected error: {err}");
}

#[test]
fn carried_tear_off_registers_pending_window_view_instead_of_drag_start_view() {
    let transfers = Mutex::new(Transfers::default());
    let torn_off = Mutex::new(HashMap::new());
    let token = "tok-pending-view";
    let mut drag_start_view = sample_file_view("pending.rs");
    drag_start_view.label = String::new();
    drag_start_view.view_number = 0;
    transfers
        .lock()
        .unwrap()
        .begin(token.into(), "main", drag_start_view)
        .unwrap();
    let expected_pending = ItemWindowView {
        label: "item-file-42".into(),
        title: "pending.rs".into(),
        view_number: 42,
        kind: "file".into(),
        project_id: "proj-1".into(),
        session_id: None,
        root_id: Some("root-1".into()),
        path: Some("pending.rs".into()),
        file_id: None,
        worktree_id: None,
        branch_id: None,
        stage_id: None,
    };

    let promoted_views: RefCell<Vec<ItemWindowView>> = RefCell::new(Vec::new());
    let notices: RefCell<Vec<Notice>> = RefCell::new(Vec::new());

    ready_transfer_with(&transfers, token, "main", |_, _| panic!("not torn off yet")).unwrap();
    settle_live_with(
        &transfers,
        &torn_off,
        token,
        "item-file-42",
        LiveOutcome::TornOff,
        |_| true,
        |_| panic!("unexpected close"),
        |tok, delivery| {
            assert!(matches!(delivery, Delivery::TearOff { .. }));
            let handled = deliver_carried_tear_off_with(
                &transfers,
                &torn_off,
                tok,
                |label| {
                    assert_eq!(label, "item-file-42");
                    Some(expected_pending.clone())
                },
                |label, view| {
                    assert_eq!(label, "item-file-42");
                    promoted_views.borrow_mut().push(view.clone());
                    Ok(())
                },
                |_| panic!("unexpected close"),
                |notice| notices.borrow_mut().push(notice),
            );
            assert!(handled);
        },
        |notice| notices.borrow_mut().push(notice),
    );

    let views = promoted_views.borrow();
    assert_eq!(views.len(), 1);
    assert_eq!(views[0].label, "item-file-42");
    assert_eq!(views[0].view_number, 42);
    assert_eq!(notices.borrow().len(), 1);
    assert_eq!(notices.borrow()[0].settled, Settled::Committed);
}
