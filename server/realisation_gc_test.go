package server_test

import "testing"

// Two builds of a floating CA derivation can differ and share the build
// trace's key; the cache keeps one trace for both. Each build's push declares
// that the trace refers to the narinfo of its own output (as the client does),
// so the trace keeps both outputs for as long as any closure keeps the trace,
// and the one it names is never left without its narinfo or NAR.
func TestGC_BuildTraceKeepsTheOutputsItWasPushedFor(t *testing.T) {
	t.Parallel()

	service := claimService(t)
	defer service.Close()

	const trace = "build-trace-v2/3ny5n3w5lva8f9saqkcjrdgpx5zvpgv7-ca-fixture.drv/out.doi"

	first, second := newBuild(1, 1, 1), newBuild(2, 2, 1)

	for _, bld := range []build{first, second} {
		completePush(t, service, createPush(t, service, bld.keys(), []map[string]any{
			{"key": bld.keys()[0], "type": "narinfo", "refs": []string{bld.nars[0], trace}},
			{"key": bld.nars[0], "type": "nar", "refs": []string{}},
			{"key": trace, "type": "realisation", "refs": []string{bld.keys()[0]}},
		}).ID)
	}

	alive := func(keys ...string) int {
		return countRows(t, service, `SELECT count(*) FROM objects WHERE key = any($1) AND deleted_at IS NULL`, keys)
	}

	// The first build's closure expires; the second still reaches the trace.
	_, err := service.Pool.Exec(t.Context(), `DELETE FROM closures WHERE key = $1`, first.keys()[0])
	ok(t, err)
	collectGarbage(t, service)

	if n := alive(first.keys()[0], first.nars[0], trace); n != 3 {
		t.Fatalf("%d of the 3 objects the trace names are left", n)
	}

	// With the last closure gone nothing keeps either build.
	_, err = service.Pool.Exec(t.Context(), `DELETE FROM closures`)
	ok(t, err)
	collectGarbage(t, service)

	everything := []string{first.keys()[0], first.nars[0], second.keys()[0], second.nars[0], trace}
	if n := alive(everything...); n != 0 {
		t.Fatalf("%d objects outlived every closure", n)
	}
}
