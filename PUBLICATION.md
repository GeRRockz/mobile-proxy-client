# Publication and security policy

- Publish only the source and build instructions needed to reproduce Kagi, together with the original third-party licenses and notices.
- Never commit secrets, account credentials, VPN subscription URLs, production endpoints, server inventories, personal data or environment-specific credentials.
- Integration tests that require real services must accept their host, username and credentials via untracked environment variables or local configuration; use placeholder literals in automated tests.
- Do not commit generated binaries, signed app packages, local build/IDE files, unrelated software archives, private infrastructure notes, or proprietary SDKs/tools.
- Before a release, review the entire candidate Git tree and any history, tags, release assets and metadata to be exposed. A clean working tree alone is not sufficient. Rotate any credentials that may have been inadvertently committed.
- Preserve upstream copyright and licenses; see [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md). Do not publish binaries until their corresponding source and required notices have been verified.
