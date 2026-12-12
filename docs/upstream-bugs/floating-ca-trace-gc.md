# Floating-CA build traces can outlive the outputs they name

Status: present in upstream `Mic92/niks3` at c3ca536, and therefore in this
fork. Not yet reported upstream. Found while reviewing the 2026-12-12 upstream
sync (PR #24); a client-side attempt to work around it was reverted because it
trades one problem for another (see below).

## The bug

A build trace is stored under `build-trace-v2/<drv>/<output>.doi`. Two builds of
one floating content-addressed derivation can produce different output paths
(different machines, a non-reproducible build). They share the key, so the
server keeps one trace: whichever was pushed last names its output.

GC decides what to keep from references. The narinfo of each build refers to
the trace, but the trace refers to nothing. When the closure holding build A
expires, GC deletes A's narinfo and NAR. The trace survives, because build B's
narinfo (or anything else live) still refers to it, and it can still name A.
Substituting the trace's realisation then resolves to an output that is not in
the cache.

## Reproductions

1. **Two outputs, one trace.** Push build A (output `a`), then build B (output
   `b`) of the same derivation, so `.doi` names `b`. Expire A and run GC: A's
   narinfo is deleted, as it should be. Now push B with its trace, expire B and
   keep A: the trace names `b`, whose narinfo is gone. Equivalently, with the
   trace last written by the build whose closure expires first, a live trace
   points at a collected output.
2. **Legacy trace.** A `.doi` published by an older client names output A and
   has no reverse reference to A's narinfo. A newer client then pushes output
   B under the same key. The trace still points at A (or at B, with the older
   record's references gone), and once A's closure is collected the trace names
   a path that no longer exists.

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
