---
group: config
rule: Pin GitHub Actions to a full commit SHA, with the version in a comment (uses: owner/action@<40-char sha> # v4.1.7). Tags can be moved.
check: grep:^\s*-?\s*uses:\s*["']?[\w.-]+/[\w./-]+\x40[^\s"'#]{1,39}["']?\s*(#.*)?$@.github/workflows/*.yml,.github/workflows/*.yaml,.github/actions/**/*.yml
fix: Pin pnpm/action-setup to a commit SHA
mistake: Install pnpm in CI
variant: uses: 'docker/login-action@v3' (quoted, extra spaces) in another workflow
---
A moved tag runs new code with the workflow's secrets. Pinning by SHA
means an update is a reviewed diff (Dependabot keeps the comments current).
