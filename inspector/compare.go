package inspector

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// CompareInspections takes before/after images of the same room and returns
// a report of what changed between inspections.
func (c *Client) CompareInspections(ctx context.Context, beforePath, afterPath string, meta RoomMeta) (*ComparisonReport, error) {
	beforeURI, err := encodeImageToDataURI(beforePath)
	if err != nil {
		return nil, fmt.Errorf("encoding before image: %w", err)
	}

	afterURI, err := encodeImageToDataURI(afterPath)
	if err != nil {
		return nil, fmt.Errorf("encoding after image: %w", err)
	}

	return c.compareDataURIs(ctx, beforeURI, afterURI, meta)
}

// CompareInspectionsBytes compares in-memory before/after images without temp files.
func (c *Client) CompareInspectionsBytes(ctx context.Context, before []byte, beforeName string, after []byte, afterName string, meta RoomMeta) (*ComparisonReport, error) {
	beforeURI := encodeBytesToDataURI(before, beforeName)
	afterURI := encodeBytesToDataURI(after, afterName)
	return c.compareDataURIs(ctx, beforeURI, afterURI, meta)
}

func (c *Client) compareDataURIs(ctx context.Context, beforeURI, afterURI string, meta RoomMeta) (*ComparisonReport, error) {
	parts := []contentPart{
		{Type: "text", Text: "Image 1 (BEFORE):"},
		{Type: "image_url", ImageURL: &imageURL{URL: beforeURI}},
		{Type: "text", Text: "Image 2 (AFTER):"},
		{Type: "image_url", ImageURL: &imageURL{URL: afterURI}},
		{Type: "text", Text: fmt.Sprintf("Compare these two inspection photos of %s in %s.", meta.RoomName, meta.FloorUnit)},
	}

	raw, err := c.sendChat(ctx, compareSystemPrompt, parts)
	if err != nil {
		return nil, err
	}

	var result struct {
		BeforeCondition string  `json:"before_condition"`
		BeforeSummary   string  `json:"before_summary"`
		AfterCondition  string  `json:"after_condition"`
		AfterSummary    string  `json:"after_summary"`
		ResolvedIssues  []Issue `json:"resolved_issues"`
		NewIssues       []Issue `json:"new_issues"`
		UnchangedIssues []Issue `json:"unchanged_issues"`
		Summary         string  `json:"summary"`
	}
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return nil, fmt.Errorf("parsing model response: %w\nraw response: %s", err, raw)
	}

	beforeIssues := make([]Issue, 0, len(result.ResolvedIssues)+len(result.UnchangedIssues))
	beforeIssues = append(beforeIssues, result.ResolvedIssues...)
	beforeIssues = append(beforeIssues, result.UnchangedIssues...)

	afterIssues := make([]Issue, 0, len(result.NewIssues)+len(result.UnchangedIssues))
	afterIssues = append(afterIssues, result.NewIssues...)
	afterIssues = append(afterIssues, result.UnchangedIssues...)

	return &ComparisonReport{
		RoomMeta: meta,
		BeforeAnalysis: RoomAnalysis{
			RoomMeta:         meta,
			Issues:           beforeIssues,
			Summary:          result.BeforeSummary,
			OverallCondition: result.BeforeCondition,
		},
		AfterAnalysis: RoomAnalysis{
			RoomMeta:         meta,
			Issues:           afterIssues,
			Summary:          result.AfterSummary,
			OverallCondition: result.AfterCondition,
		},
		ResolvedIssues:  result.ResolvedIssues,
		NewIssues:       result.NewIssues,
		UnchangedIssues: result.UnchangedIssues,
		Summary:         result.Summary,
		GeneratedAt:     time.Now(),
	}, nil
}
