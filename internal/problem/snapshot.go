package problem

// cloneRevisionHistory lives here; per-entity persistence moved to
// persist.go (catalog / problem / testdata rows in state.entities).

func cloneRevisionHistory(in []Revision) []Revision {
	out := make([]Revision, len(in))
	for i, r := range in {
		out[i] = cloneRevision(r)
	}
	return out
}
