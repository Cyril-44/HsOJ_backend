package problem

import (
	"time"

	"github.com/google/uuid"
)

type auditHead struct {
	Current   uuid.UUID  `json:"currentRevisionId"`
	Published uuid.UUID  `json:"publishedRevisionId,omitempty"`
	ACL       uuid.UUID  `json:"aclRevisionId,omitempty"`
	DeletedAt *time.Time `json:"deletedAt,omitempty"`
}
