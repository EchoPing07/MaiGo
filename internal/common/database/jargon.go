package memory

import "time"

type JargonCreatedBy string

const (
	JargonCreatedByAI     JargonCreatedBy = "AI"
	JargonCreatedByManual JargonCreatedBy = "MANUAL"
)

// Jargon mirrors the v1.4.9 jargon version row, including virtual snapshot IDs.
type Jargon struct {
	ID                 int64           `gorm:"primaryKey"`
	Content            string          `gorm:"type:text;not null;index"`
	EvidenceMessages   *string         `gorm:"column:evidence_messages;type:text"`
	ScopeKind          string          `gorm:"column:scope_kind;type:text;not null;default:chat"`
	ScopeID            string          `gorm:"column:scope_id;type:text;not null;default:''"`
	BaselineID         *int64          `gorm:"column:baseline_id"`
	Archived           bool            `gorm:"column:archived;not null;default:false"`
	Revision           int             `gorm:"column:revision;not null;default:0"`
	ContributingChats  *string         `gorm:"column:contributing_chats;type:text"`
	AllowUpdate        bool            `gorm:"column:allow_update;not null;default:true"`
	Meaning            string          `gorm:"type:text;not null"`
	SessionIDDict      string          `gorm:"column:session_id_dict;type:text;not null"`
	Count              int             `gorm:"not null;default:0"`
	IsJargon           *bool           `gorm:"column:is_jargon"`
	IsComplete         bool            `gorm:"column:is_complete;not null;default:false"`
	IsGlobal           bool            `gorm:"column:is_global;not null;default:false"`
	LastInferenceCount int             `gorm:"column:last_inference_count;not null;default:0"`
	CreatedBy          JargonCreatedBy `gorm:"column:created_by;type:text;not null"`
	CreatedTimestamp   time.Time       `gorm:"column:created_timestamp;index;not null"`
	UpdatedTimestamp   time.Time       `gorm:"column:updated_timestamp;not null"`
}

func (Jargon) TableName() string { return "jargons" }

// JargonSnapshotMember maps a signed virtual-ID range to one frozen scope snapshot.
type JargonSnapshotMember struct {
	EndID    int64   `gorm:"column:end_id;primaryKey;autoIncrement:false"`
	Shift    int64   `gorm:"column:shift;not null"`
	Snapshot string  `gorm:"column:snapshot;type:text;not null;index"`
	Chat     *string `gorm:"column:chat;type:text;uniqueIndex"`
}

func (JargonSnapshotMember) TableName() string { return "jargon_snapshot_members" }

type JargonDeferredLearning struct {
	RecordID         uint   `gorm:"column:record_id;primaryKey"`
	SourceSessionID  string `gorm:"column:source_session_id;type:text;not null;index"`
	NeedsDispatch    bool   `gorm:"column:needs_dispatch;not null;default:true"`
}

func (JargonDeferredLearning) TableName() string { return "jargon_deferred_learning" }
