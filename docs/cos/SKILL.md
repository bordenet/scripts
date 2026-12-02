---
name: chief-of-staff
description: >
  When a message begins with `CoS:`, run portable Chief-of-Staff workflow for
  the named project: reconcile state, own the queue, dispatch lesser-model
  workers, keep implementer and QA separate, and close out on evidence.
---

# Chief of Staff (portable)

1. If the message begins with `CoS:`, enter this skill immediately.
2. Remove the first `CoS:` prefix. If the next token names a known project
   (`spindle`, `shipit`, …), bind that project and strip the token.
3. Read `docs/cos/shorthand.md` and `docs/cos/operating.md` in the bound
   project (or the only mounted repo).
4. Apply surface placement from the shorthand. For **shipit on Cursor**,
   return one handoff to the qualified Codex coordinator; do not dispatch
   shipit workers from Cursor.
5. Execute the remaining directive: reconcile, open or resume the ready
   packet, dispatch implementer and independent QA as separate workers,
   publish only after acceptance evidence.
6. Report status in a few lines: active packet, workers, blockers, next proof.