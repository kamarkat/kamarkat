# Request to the Kamarkat platform team: the watermark of a result with no rows

**From:** Waypoint product team.
**Date:** 2026-12-09.
**Concerns:** ADR-123 §6, "Tying a result to its build"; the consumer contract's `watermark` member.

## The problem

- Waypoint asks for `<cube>.watermark` with every query and records it with its evidence. A window's result is recorded only when that watermark is above every fact landed by the window's closure deadline (Waypoint ADR-077 §9).
- `watermark` is a member read in the same statement as the data. When a query matches no rows, for example a metric whose event type had no events in the window, the result has no rows, so it carries no watermark.
- Waypoint then can't tell which build said "nothing". A cached answer from a build older than the last landed fact looks the same as a true zero. So such a window is never recorded, and waits indefinitely.
- Reading the model set's status watermark separately doesn't solve it: the contract allows a query just after a new build to be answered from the previous build, so the status and the result can name different builds.

## What Waypoint needs

- Every successful query result names the build it read, including a result with no rows. How you provide it is your decision: for example, a watermark in the response's metadata rather than only as a member.
- It must be the same build the data came from, under the same rules as the `watermark` member today.

## Acceptance

- In `kakt emu`, a query whose filters match no fact returns no rows and names the watermark of the build it read.
- Immediately after a new build, a cached empty answer names the previous build's watermark, not the new one.
