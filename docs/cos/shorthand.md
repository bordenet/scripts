# CoS shorthand (portable)

A single intake door so Matt can ask any surface to run Chief-of-Staff
workflow against any project. Origin: shipit's `CoS:` route, generalized
for spindle and other repos.

## Invocation

```text
CoS: <project> <directive>
```

Examples:

```text
CoS: spindle continue M1
CoS: shipit full status
CoS: golden-agents progress the ready queue
```

If the project is already the session's only mounted repo, the project token
may be omitted:

```text
CoS: continue the ready milestone
```

Strip the first `CoS:` (and the project token when present). Do not ask Matt
to restate the request. Do not search for a separate "Chief of Staff agent"
unless the project's placement rules name one.

## What CoS always does

1. **Reconcile** current refs, open PRs, and the project's milestone or task
   queue.
2. **Own the queue** as frontier orchestrator. Prefer lesser-model workers for
   implementation and a *different* lesser-model worker for QA.
3. **One packet, one owner, one path claim.** No two writers on the same files.
4. **Successive milestones** unless the project explicitly allows disjoint
   parallel packets.
5. **Closeout** only on independent QA PASS (or the project's equivalent),
   then publish under that project's git rules.
6. **Escalate to Matt** only for authority, spend, credentials, or a change to
   sealed acceptance criteria.

## Surface placement

| Surface | Default CoS behavior |
| --- | --- |
| **Codex** | Full coordinator. Dispatch workers and publish when the project allows. |
| **Claude Code** | Full coordinator when the project ships a CoS skill or `shipit-chief-of-staff` agent. |
| **Cursor** | Recovery and historical receipts by default for **shipit**. For shipit `CoS:`, return one handoff to the qualified Codex coordinator; do not take over in-flight shipit workers. For other projects that carry `docs/cos/operating.md` (or this file), Cursor may run CoS in-session. |
| **Grok Build** | Same as Cursor for non-shipit projects: run CoS in-session when the repo documents it. |

Project-local rules always win. Shipit's fleet plan keeps Cursor dispatch
retired for shipit engineering.

## Minimum project kit

A repo is CoS-ready when it has:

| Artifact | Purpose |
| --- | --- |
| `docs/cos/operating.md` (or this shorthand + a one-page operating note) | Roles, queue, dispatch, closeout |
| A current milestone or task packet with binary acceptance criteria | What "done" means |
| Ordinary git branch/PR rules | How workers publish |

Optional: a harness skill that triggers on the `CoS:` prefix (shipit already
has `skills/chief-of-staff/SKILL.md`).

## Spin-off status

This file is the portable contract seed. Install by copying into a project's
`docs/cos/` and, where the harness supports it, a `CoS:` skill that points
here. Do not fork shipit's full supervised-operator toolchain unless the
project needs it.