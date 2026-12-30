//! rfd's GTK backend ignores parent handles; GTK owns this transient relationship.
use gtk::prelude::*;
use super::{build_dialog_spec, choice_for_action, Choice, ConfirmationPrompt, DialogAction};

const RESPONSE_OPEN_RUNNING: u16 = 1;

pub(super) async fn show(
    parent: &tauri::WebviewWindow,
    prompt: &ConfirmationPrompt,
) -> Result<Choice, String> {
    let (send, receive) = tokio::sync::oneshot::channel();
    let owner = parent.clone();
    let prompt = prompt.clone();
    parent.run_on_main_thread(move || {
        let result = owner.gtk_window().map_err(|error| error.to_string()).and_then(|parent| {
            let spec = build_dialog_spec(&prompt);
            let dialog = gtk::MessageDialog::new(Some(&parent),
                gtk::DialogFlags::MODAL | gtk::DialogFlags::DESTROY_WITH_PARENT,
                gtk::MessageType::Info, gtk::ButtonsType::None, spec.title);
            dialog.set_title(spec.title);
            dialog.set_secondary_text(Some(&spec.description));
            for button in &spec.buttons {
                let response_type = match button.action {
                    DialogAction::Quit => gtk::ResponseType::Ok,
                    DialogAction::OpenRunning => gtk::ResponseType::Other(RESPONSE_OPEN_RUNNING),
                    DialogAction::Cancel => gtk::ResponseType::Cancel,
                };
                let widget = dialog.add_button(button.label, response_type);
                if button.is_default {
                    dialog.set_default_response(response_type);
                    widget.grab_focus();
                }
            }
            let dont_ask_check = spec.dont_ask_again_label.map(|label| {
                let check = gtk::CheckButton::with_label(label);
                check.show();
                dialog.content_area().pack_end(&check, false, false, 4);
                check
            });
            let (Some(accessible), Some(parent_accessible)) = (dialog.accessible(), parent.accessible()) else {
                dialog.close();
                return Err("Exit confirmation could not bind its accessible modal parent.".to_owned());
            };
            accessible.set_role(gtk::atk::Role::Dialog);
            accessible.set_name(spec.title);
            if !accessible.add_relationship(gtk::atk::RelationType::SubwindowOf, &parent_accessible) {
                dialog.close();
                return Err("Exit confirmation could not record its accessible parent relationship.".to_owned());
            }
            let response = dialog.run();
            let dont_ask_again = dont_ask_check.as_ref().is_some_and(|c| c.is_active());
            dialog.close();
            Ok(choice_for_gtk_response(response, dont_ask_again, &prompt))
        });
        let _ = send.send(result);
    }).map_err(|error| error.to_string())?;
    receive.await.map_err(|_| "Exit confirmation closed before returning its choice.".to_owned())?
}

fn choice_for_gtk_response(
    response: gtk::ResponseType,
    dont_ask_again: bool,
    prompt: &ConfirmationPrompt,
) -> Choice {
    let action = if response == gtk::ResponseType::Ok {
        DialogAction::Quit
    } else if response == gtk::ResponseType::Other(RESPONSE_OPEN_RUNNING) {
        DialogAction::OpenRunning
    } else {
        DialogAction::Cancel
    };
    choice_for_action(action, dont_ask_again, prompt)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::app_exit::confirmation::{
        plan_confirmation, BackgroundCommandFact, WorkFacts, CANCEL, DONT_ASK_AGAIN, KEEP_WORKING,
        OPEN_RUNNING, QUIT,
    };

    #[test]
    fn only_the_explicit_quit_response_approves() {
        let facts = WorkFacts {
            active_work_count: 1,
            background_processes: vec![BackgroundCommandFact {
                project_id: "proj-1".into(),
                ..Default::default()
            }],
        };
        let bg_prompt = plan_confirmation(Ok(&facts), false).expect("background warning");
        let bg_spec = build_dialog_spec(&bg_prompt);
        let bg_labels: Vec<&str> = bg_spec.buttons.iter().map(|b| b.label).collect();
        assert_eq!(bg_labels, vec![QUIT, OPEN_RUNNING, CANCEL]);
        assert_eq!(bg_spec.dont_ask_again_label, Some(DONT_ASK_AGAIN));

        let fg_prompt = plan_confirmation(Ok(&facts), true).expect("foreground warning");
        let fg_spec = build_dialog_spec(&fg_prompt);
        let fg_labels: Vec<&str> = fg_spec.buttons.iter().map(|b| b.label).collect();
        assert_eq!(fg_labels, vec![QUIT, KEEP_WORKING]);
        assert_eq!(fg_spec.dont_ask_again_label, None);

        assert_eq!(
            choice_for_gtk_response(gtk::ResponseType::Ok, false, &bg_prompt),
            Choice::Quit { dont_ask_again: false }
        );
        assert_eq!(
            choice_for_gtk_response(gtk::ResponseType::Ok, true, &bg_prompt),
            Choice::Quit { dont_ask_again: true }
        );
        assert_eq!(
            choice_for_gtk_response(gtk::ResponseType::Ok, true, &fg_prompt),
            Choice::Quit { dont_ask_again: false }
        );
        assert_eq!(
            choice_for_gtk_response(
                gtk::ResponseType::Other(RESPONSE_OPEN_RUNNING),
                false,
                &bg_prompt
            ),
            Choice::OpenRunning
        );
        for response in [gtk::ResponseType::None, gtk::ResponseType::DeleteEvent,
                         gtk::ResponseType::Cancel, gtk::ResponseType::Close,
                         gtk::ResponseType::Accept, gtk::ResponseType::Yes] {
            assert_eq!(
                choice_for_gtk_response(response, false, &bg_prompt),
                Choice::KeepWorking
            );
        }
    }
}
