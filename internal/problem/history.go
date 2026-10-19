package problem

// cloneRevisionHistory isolates values returned by business operations.

func cloneRevisionHistory(in []Revision) []Revision {
	out := make([]Revision, len(in))
	for i, r := range in {
		out[i] = cloneRevision(r)
	}
	return out
}
