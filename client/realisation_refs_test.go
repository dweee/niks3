package client_test

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/Mic92/niks3/client"
)

// Two builds of one floating CA derivation, such as on different machines,
// may produce different outputs. They share the build trace's key, and the
// first push to reach the cache decides what the server keeps for it. If only
// the narinfo referred to the trace, the trace would outlive the narinfo of
// the output it names once that one's closure expired, and name a path the
// cache no longer has. So the trace refers to the narinfo of its output too.
func TestPrepareClosuresRealisationKeepsItsOutput(t *testing.T) {
	t.Parallel()

	const (
		drv = "3ny5n3w5lva8f9saqkcjrdgpx5zvpgv7-ca-fixture.drv"
		key = "build-trace-v2/" + drv + "/out.doi"
	)

	for _, tc := range []struct{ path, hash, narHash string }{
		{
			"/nix/store/l7cppcmmzf8ikklbkwx0dsnxsqsndlr7-ca-fixture",
			"l7cppcmmzf8ikklbkwx0dsnxsqsndlr7",
			"sha256:0000000000000000000000000000000000000000000000000000",
		},
		{
			"/nix/store/zvi3467pwnaq46bmjw4lxkfdd415xc0g-ca-fixture",
			"zvi3467pwnaq46bmjw4lxkfdd415xc0g",
			"sha256:1111111111111111111111111111111111111111111111111111",
		},
	} {
		var narHash client.Hash
		if err := narHash.UnmarshalJSON([]byte(`"` + tc.narHash + `"`)); err != nil {
			t.Fatal(err)
		}

		pathInfos := map[string]*client.PathInfo{tc.path: {Path: tc.path, NarHash: narHash, NarSize: 1}}
		realisations := map[string]*client.RealisationInfo{
			key: {DrvPath: drv, OutputName: "out", OutPath: filepath.Base(tc.path)},
		}

		result, err := client.PrepareClosures([]string{tc.path}, pathInfos, realisations)
		if err != nil {
			t.Fatal(err)
		}

		var found bool

		for _, closure := range result.Closures {
			for _, object := range closure.Objects {
				if object.Key != key {
					continue
				}

				found = true

				if !slices.Equal(object.Refs, []string{tc.hash + ".narinfo"}) {
					t.Errorf("build trace of %s refers to %v, want its output's narinfo", tc.path, object.Refs)
				}
			}
		}

		if !found {
			t.Errorf("build trace missing from the closure of %s", tc.path)
		}
	}
}
