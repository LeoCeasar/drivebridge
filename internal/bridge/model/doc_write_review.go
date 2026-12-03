package model

type DocWriteDifference struct {
	BlockID       string `json:"-"`
	Line          int    `json:"line"`
	DocumentLine  int    `json:"document_line,omitempty"`
	RemovedSpaces int    `json:"removed_spaces"`
}

// DocWriteReview exposes observation and request evidence separately.
type DocWriteReview struct {
	OperationID         string              `json:"operation_id"`
	Version             uint64              `json:"version"`
	Generation          uint64              `json:"generation"`
	Submitted           uint64              `json:"submitted_generation"`
	BaseRevision        string              `json:"base_revision,omitempty"`
	Revision            string              `json:"revision,omitempty"`
	ReceiptRevision     string              `json:"receipt_revision,omitempty"`
	Reason              string              `json:"reason"`
	Effective           int                 `json:"effective_checks"`
	Failed              int                 `json:"failed_checks"`
	Paused              bool                `json:"paused"`
	ReadyToPublish      bool                `json:"ready_to_publish,omitempty"`
	CanContinue         bool                `json:"can_continue,omitempty"`
	ContinuationPending bool                `json:"continuation_pending,omitempty"`
	Accepted            bool                `json:"accepted"`
	Difference          *DocWriteDifference `json:"difference,omitempty"`
}

type DocWriteReviewRequest struct {
	JobID              JobID  `json:"job_id"`
	Action             string `json:"action"`
	ExpectedOperation  string `json:"expected_operation"`
	ExpectedVersion    uint64 `json:"expected_version"`
	ExpectedGeneration uint64 `json:"expected_generation"`
	ExpectedRevision   string `json:"expected_revision,omitempty"`
	ConfirmContinue    bool   `json:"confirm_continue,omitempty"`
}
