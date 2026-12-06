# Security policy

## Supported versions

| Version | Supported |
| ------- | --------- |
| Latest release | ✅ |
| Everything older | ❌ |

shelfpress is pre-1.0 and maintained by one person. Fixes land in a new release
from `main`; there are no backports to earlier tags, and no long-term support
branches. If you are running an older version, the upgrade *is* the fix.

This is deliberately a short table. A matrix implying a backport policy that
nobody is staffed to honour would be worse than saying plainly that only the
latest release is supported.

## Reporting a vulnerability

**Please report privately, not in a public issue.**

Use GitHub's private vulnerability reporting:
[**Report a vulnerability**](https://github.com/tobeck/shelfpress/security/advisories/new).
It is enabled on this repository, so the form is live and the report reaches the
maintainer without anything becoming public.

No PGP key, and no security email address — a channel nobody monitors is worse
than no channel at all, and GitHub's form already provides private
back-and-forth plus a path to a published advisory and CVE.

### What to expect

Honest numbers from a solo maintainer, not a corporate SLA:

| | |
| --- | --- |
| Acknowledgement | within 7 days |
| Assessment and plan | within 14 days of acknowledgement |
| Fix for a confirmed issue | in the next release; sooner if it is exploitable without user interaction |
| Credit | by name or handle, as you prefer — or anonymously |

If a report goes unanswered past those windows, it is because something went
wrong rather than because it was ignored: please open a public issue asking only
"is private reporting being monitored?", with no detail, to nudge it.

Disclosure is coordinated: the advisory is published once a fix is released, or
after 90 days, whichever comes first. That window is a default rather than a
promise — if you need a different timeline, say so in the report and it can be
discussed.

There is **no bug bounty.** This is an unfunded hobby project, and implying
otherwise would be dishonest.

## Threat model

shelfpress is a CLI that runs in CI. It holds **a BookStack API token with
write access to a wiki**, and it reads **untrusted markdown from a repository**.
Those are the two things worth attacking.

**A leaked token** lets an attacker read, modify, and delete content in the
target BookStack instance with the permissions of the token's owner — and, in
CI, the token is usually an admin's. shelfpress treats this as the primary risk:

- Secrets are never written to logs or report output. `Config.Redacted()`
  replaces both token fields with `[redacted]` before a configuration is
  rendered anywhere a user can see it, and `Config.String()` goes through it —
  a deliberate, tested guarantee rather than an accident (rule 6 in
  [CLAUDE.md](CLAUDE.md)).
- The token should come from the environment (`BOOKSTACK_TOKEN_ID` /
  `BOOKSTACK_TOKEN_SECRET`) or from a flag in CI. A config file *can* hold one,
  so **do not commit `.shelfpress.yml` with a token in it** — that is on you,
  not a flaw in the tool.
- A report that shows a token reaching stdout, stderr, a report file, or an
  error message is a vulnerability — please report it.

**Malicious markdown** is the input shelfpress cannot vouch for: in a public
repository, anyone able to open a pull request can influence what the tool
parses. shelfpress parses markdown for structure only and sends it to BookStack
through the API's `markdown` field without converting it to HTML locally, which
keeps rendering — and therefore the sanitising of anything script-like — on
BookStack's side. Worth reporting here:

- Markdown that makes shelfpress write outside its own managed content. Only
  content tagged `sp-managed-by: shelfpress` is ever modified; untagged content
  belongs to the user and must never be edited or deleted.
- A crafted file path that escapes the configured docs root, or a frontmatter
  value that forges another document's identity (`sp-source` is how a page is
  matched to a file).
- Input that crashes or hangs a sync in a way that could deny service to a CI
  pipeline.

**Destructive behaviour by design.** shelfpress is built to delete: pruning
removes BookStack pages whose source file has disappeared. That behaviour
arrives in v0.3 and is not in the latest release yet. When it lands it will be
intended, documented, and configurable, and BookStack's deletes are soft, so
pruned content goes to its recycle bin. Correct pruning of correctly-tagged
content will not be a vulnerability — deleting content shelfpress does not
manage is, and so is deleting content whose source file still exists.

## Out of scope

Not vulnerabilities in shelfpress:

- **Vulnerabilities in BookStack itself.** Report those to
  [BookStack](https://github.com/BookStackApp/BookStack/security/policy).
- **The development environment in `deploy/dev/`.** Its credentials and
  encryption key are fixed, public, and committed on purpose; it binds to
  loopback and exists to be thrown away. That it is insecure is the documented
  design, not a finding.
- **A token you leaked yourself** — committed to a repository, printed by your
  own CI configuration, or granted more BookStack permission than the sync
  needs.
- Anything requiring an attacker who already controls the CI runner, the
  BookStack server, or the maintainer's machine. With that access, the token is
  already theirs.
- Missing hardening with no exploit path (a header shelfpress does not send, a
  dependency CVE in code it does not execute). Send these as a normal issue —
  they may well be worth fixing, just not through this process.
- Reports consisting only of automated scanner output, with no analysis of
  whether the finding is reachable in shelfpress.
