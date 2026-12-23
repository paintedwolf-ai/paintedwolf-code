# Verify the artifact promoted to a destination

1. Select one release output and identify the expected source revision, builder, workflow, input policy and destination. Record the artifact digest from the build. Treat human-readable tags as pointers whose targets may change.
2. Inspect how the builder creates provenance and how the consumer validates it. Verify the signer or workload against a separately configured trust policy. Match the attested subject digest, source and builder to the intended release. A valid signature alone cannot establish that the right job produced these bytes.
3. Follow the artifact through staging and promotion. Compare immutable identities at each handoff. If packaging or signing changes the bytes, record the new digest and the trusted transformation linking it to the previous output.
4. Check whether a missing or mismatched required attestation blocks promotion. Exercise the verifier against an approved fixture and an unrelated artifact in a non-publishing environment. Report advisory checks separately.
5. {% if profile_has_skills_read %}For requested release assembly, use `skills_read` for `prepare-a-release` if listed.{% else %}Keep the release handoff scoped to the evidence available.{% endif %} Return the observed source, builder, digest, verification result and any missing external evidence. Keep signing, tagging and deployment within the requested scope.

Example — staging and production select the same image digest. The policy verifies the build identity and reviewed source for that digest. A different digest behind the same tag needs its own verification.
