import { SystemNudge } from "../SystemNudge.tsx";

type Props = {
  onAddFolder: () => void;
  onDismiss: () => void;
};

/** Notification-stack nudge when a non-draft project has no attached folder. */
export function NoFolderBanner(props: Props) {
  return (
    <SystemNudge
      testId="nofolder-banner"
      title="No folder attached"
      description="Add a folder to work with its files."
      secondaryAction={{
        label: "Not now",
        testId: "nofolder-dismiss",
        onClick: () => props.onDismiss(),
      }}
      primaryAction={{
        label: "Add folder",
        testId: "nofolder-add",
        onClick: () => props.onAddFolder(),
      }}
      onDismiss={() => props.onDismiss()}
    />
  );
}
