package inspector

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

type RoomMeta struct {
	RoomName    string    `json:"room_name"`
	FloorUnit   string    `json:"floor_unit"`
	InspectedAt time.Time `json:"inspected_at"`
}

type Issue struct {
	Category    string     `json:"category"`    // "Wall Damage", "Flooring", "Appliance", "Fixture"
	Severity    string     `json:"severity"`    // "minor", "moderate", "severe"
	Description string     `json:"description"`
	Location    string     `json:"location"`    // "north wall near window"
	Confidence  Confidence `json:"confidence"`  // 0.0 - 1.0 (or "high", "0.85", etc.)
}

// Confidence handles LLMs returning confidence as float64, numeric string ("0.9"),
// or qualitative string ("high", "medium", "low").
type Confidence float64

func (c *Confidence) UnmarshalJSON(b []byte) error {
	var f float64
	if err := json.Unmarshal(b, &f); err == nil {
		*c = Confidence(f)
		return nil
	}

	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		s = strings.TrimSpace(strings.ToLower(s))
		if parsed, err := strconv.ParseFloat(s, 64); err == nil {
			*c = Confidence(parsed)
			return nil
		}
		switch s {
		case "very high":
			*c = 0.95
		case "high":
			*c = 0.85
		case "moderate", "medium":
			*c = 0.65
		case "low":
			*c = 0.4
		case "very low":
			*c = 0.2
		default:
			*c = 0.5
		}
		return nil
	}

	*c = 0.5
	return nil
}

func (c Confidence) MarshalJSON() ([]byte, error) {
	return json.Marshal(float64(c))
}

type RoomAnalysis struct {
	RoomMeta         RoomMeta `json:"room_meta"`
	Issues           []Issue  `json:"issues"`
	Summary          string   `json:"summary"`
	OverallCondition string   `json:"overall_condition"` // "excellent", "good", "fair", "poor"
	GeneratedAt      time.Time `json:"generated_at"`
}

type ComparisonReport struct {
	RoomMeta        RoomMeta     `json:"room_meta"`
	BeforeAnalysis  RoomAnalysis `json:"before_analysis"`
	AfterAnalysis   RoomAnalysis `json:"after_analysis"`
	ResolvedIssues  []Issue      `json:"resolved_issues"`
	NewIssues       []Issue      `json:"new_issues"`
	UnchangedIssues []Issue      `json:"unchanged_issues"`
	Summary         string       `json:"summary"`
	GeneratedAt     time.Time    `json:"generated_at"`
}
