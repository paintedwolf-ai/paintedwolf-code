## Shared test infrastructure

Repository-wide source assertions read one corpus snapshot
(`lycaon/pkg/testcorpus`, and `lycaon-den/src/test/source-corpus.ts` for Den)
instead of each test walking and parsing the tree. The invariants contract,
`lycaon/test/contract/invariants/`, loads the Go tree, its type-checked program,
`schema.sql` and the catalogs once. Run each family against that snapshot with
`snibtest.Check`. Each invariant states one repository property and why it
matters. Name the anchors it requires and report violations at their source.
Give each allowed use a key and a reason. Missing anchors, stale exemptions,
unresolved references, invalid targets, unreadable inputs and empty required
selections fail the check.

Prove each rule can fail. Select it with `snibtest.Rule` and build the smallest
fixture that violates its claim. Declare the local targets it queries. Assert
the violation and its file, line and key, then change one thing and check the
passing control. Enroll each family with `snibtest.Run` in the fixture
package's `TestMain` so a rule without a demonstrated violation fails the
full suite. Unit and behavior tests belong with the code they exercise.

### Contract organization

Contract suites live in domain packages under `lycaon/test/contract/`; keep a
scanner with the contract it proves and put cross-domain mechanics under
`internal/`. The `hosted`, `release` and `runner` packages execute verification
and release scripts against stub tools, so they run where their imports change
and in every full profile rather than in `test:contract`. Laws about workflows,
the Taskfile and the verification plan are Python tests in
`scripts/verification_tests/ci` that parse the YAML and JSON and run scripts on
stub hosts; none asserts on workflow text.
