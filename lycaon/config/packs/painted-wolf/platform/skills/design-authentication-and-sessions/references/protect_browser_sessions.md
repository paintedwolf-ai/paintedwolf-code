# Check the browser boundary

1. Trace how the browser attaches credentials and which origins must participate. Include the actual public origin, trusted reverse proxy, sign-in callback and any embedded use. Verify where transport security is enforced before relying on forwarded scheme or host values.
2. Inspect the cookie emitted by the running framework. Restrict its domain, path and lifetime to the required scope. Protect session cookies against script reads and insecure transport. Choose the narrowest same-site behavior compatible with the real navigation flow. Cross-site cookies require secure transport and explicit request-forgery defenses.
3. Apply the framework's anti-forgery mechanism to state changes that receive ambient authority. Keep reads free of side effects. Restrict credentialed cross-origin access to the intended origins. Check frame and content policies for pages handling sensitive actions.
4. Bind callbacks to the initiating browser flow using the provider integration. Accept only registered callback destinations and validate any application return path before navigation.
5. {% if profile_has_page_open %}For an approved test site, use `page_open` to start an isolated browser check. Confirm the test identity before changing state.{% else %}Review the browser test fixture or supplied trace. Identify any missing live browser evidence.{% endif %} Compare an ordinary session with a denied state change missing the expected proof. Inspect cookie attributes without recording values. Check sign-out and the actual cross-site return flow if present.

Example — a sign-in redirect succeeds, but a subsequent account update without the framework's request proof leaves the account unchanged. A successful callback alone says nothing about that second boundary.
