package problem

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestLatestPublishedTestdataIgnoresUUIDAndLoadOrder(t *testing.T) {
	s := NewService(nil)
	problemID := uuid.New()
	now := time.Now().UTC()
	ids := []uuid.UUID{
		uuid.MustParse("ffffffff-ffff-4fff-8fff-ffffffffffff"),
		uuid.MustParse("00000000-0000-4000-8000-000000000001"),
		uuid.MustParse("eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"),
	}
	s.testdata[ids[0]] = TestDataRevision{ID: ids[0], RevisionNo: 1, PublishedAt: &now}
	s.testdata[ids[1]] = TestDataRevision{ID: ids[1], RevisionNo: 2, PublishedAt: &now}
	s.testdata[ids[2]] = TestDataRevision{ID: ids[2], RevisionNo: 3} // unpublished
	for _, order := range [][]uuid.UUID{{ids[1], ids[2], ids[0]}, {ids[2], ids[0], ids[1]}, {ids[0], ids[1], ids[2]}} {
		s.problemTestData[problemID] = order
		latest, ok := s.latestPublishedTestdataLocked(problemID)
		if !ok || latest.ID != ids[1] {
			t.Fatalf("selected UUID order instead of published revision number: %+v", latest)
		}
	}
}
