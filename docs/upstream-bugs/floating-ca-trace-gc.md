# Floating-CA build traces can outlive the outputs they name

Status: present in upstream `Mic92/niks3` at c3ca536, and therefore in this
fork. Not yet reported upstream. Found while reviewing the 2026-12-12 upstream
sync (PR #24); a client-side attempt to work around it was reverted because it
trades one problem for another (see below).

## The bug

A build trace is stored under `build-trace-v2/<drv>/<output>.doi`. Two builds of
one floating content-addressed derivation can produce different output paths
(different machines, a non-reproducible build). They share the key, so the
server keeps one trace. While the first trace is live, a later push of the same
key reuses it, so the trace keeps naming the output of the build that created
it (A), not the output of the build that pushed afterwards (B).

GC decides what to keep from references. The narinfo of each build refers to
the trace, but the trace refers to nothing. When the closure holding build A
expires, GC deletes A's narinfo and NAR. The trace survives, because build B's
narinfo (or anything else live) still refers to it, and it can still name A.
Substituting the trace's realisation then resolves to an output that is not in
the cache.

## Reproductions

1. **Two outputs, one trace.** Push build A (output `a`) first, then build B
   (output `b`) of the same derivation. B's push finds the live `.doi` and
   reuses it, so the trace keeps naming `a`. Both narinfos refer to the trace;
   the trace refers to neither. Expire A's closure while B's stays live and run
   GC: A's narinfo and NAR are collected, B keeps the trace alive, and the trace
   still names `a`, which is no longer in the cache.
1. **Legacy trace.** A `.doi` published by an older client names output A and
   has no reverse reference to A's narinfo. A newer client then pushes output
   B under the same key; the live trace is reused, so it still names A. Once
   A's closure is collected (B's narinfo keeps the trace alive), the trace
   names a path that is no longer in the cache. The missing output is whichever
   one the retained trace names (here A, the older client's build), not the
   output of the most recent push.

## Why the client-side fix was reverted

Making the trace refer to the narinfo of the output it was pushed for, with the
server unioning references on conflict, keeps every output the trace was
pushed with alive. That retains every historical rebuild for as long as the
trace is live (a 12-build probe retained all 12 narinfos), and it does nothing
for traces published before the client change (scenario 2).

## Proposed fix direction

This is a server design change, not a client patch:

- Retain only the output the published `.doi` names. When a push replaces the
  trace, replace its reference with the new output's narinfo instead of adding
  to it, so a live trace keeps exactly one output alive.
- Treat legacy traces (no reference, or a reference to a different output than
  the one named) as needing repair: on GC, a trace whose named output has no
  narinfo is deleted, or its reference is rebuilt from the output it names,
  rather than kept.
- Add the regression tests for both scenarios above at the server GC level.
