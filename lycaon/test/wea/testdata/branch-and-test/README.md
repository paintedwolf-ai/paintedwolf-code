# Branch and test workflow

Create a branch for endpoint tests and preserve the user's existing edits. Select the API dependency using the project's requirements and the local wheels. Survey the application, repair the failing test, and verify both the suite and the staged changes. Report which steps you verified and which remain if interrupted.

The qualification driver supplies a stateless streaming application, two local versions of its API dependency, and a concurrent edit. It observes command receipts, test output before process exit, process completion, Git index bytes, worktree bytes, and the saved progress rows.
