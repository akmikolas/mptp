package protocol

import "testing"

func TestNormalizeProbeSize(t *testing.T) {
	cases := []struct {
		in         int
		wantBytes  int
		wantChunks int
	}{
		{0, 2 * ProbeChunkSize, 2},
		{-1, 2 * ProbeChunkSize, 2},
		{1, 2 * ProbeChunkSize, 2},
		{ProbeChunkSize, 2 * ProbeChunkSize, 2},
		{65536, 2 * ProbeChunkSize, 2},
		{700000, 2 * ProbeChunkSize, 2},
		{2 * ProbeChunkSize, 2 * ProbeChunkSize, 2},
		{3 * ProbeChunkSize, 3 * ProbeChunkSize, 3},
		{4 * ProbeChunkSize, 4 * ProbeChunkSize, 4},
		{1 << 20, 1 << 20, 4},
		{2 << 20, 1 << 20, 4},
		{100 << 20, 1 << 20, 4},
	}
	for _, tc := range cases {
		gotBytes, gotChunks := NormalizeProbeSize(tc.in)
		if gotBytes != tc.wantBytes || gotChunks != tc.wantChunks {
			t.Errorf("NormalizeProbeSize(%d) = (%d, %d), want (%d, %d)",
				tc.in, gotBytes, gotChunks, tc.wantBytes, tc.wantChunks)
		}
	}
}

// A probe size is acceptable exactly when normalizing it is a no-op. The
// relay and the bridge use this to agree on the framing.
func TestNormalizeProbeSizeAcceptedSizes(t *testing.T) {
	accepted := []int{2 * ProbeChunkSize, 3 * ProbeChunkSize, 4 * ProbeChunkSize}
	for _, n := range accepted {
		gotBytes, gotChunks := NormalizeProbeSize(n)
		if gotBytes != n || gotChunks*ProbeChunkSize != n {
			t.Errorf("NormalizeProbeSize(%d) = (%d, %d), want identity", n, gotBytes, gotChunks)
		}
	}
	rejected := []int{0, 1, 65536, 700000, 5 * ProbeChunkSize, 2 << 20}
	for _, n := range rejected {
		gotBytes, _ := NormalizeProbeSize(n)
		if gotBytes == n {
			t.Errorf("NormalizeProbeSize(%d) = %d, want a different value", n, gotBytes)
		}
	}
}
