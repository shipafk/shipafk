package session

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"github.com/shipafk/shipafk/internal/rpc"
)

// ReviewComment is a comment of the member on lines of what the session changed.
type ReviewComment struct {
	Path    string `json:"path"`
	Side    string `json:"side"` // new or old
	Line    int    `json:"line"`
	EndLine int    `json:"end_line"`
	Excerpt string `json:"excerpt"`
	Text    string `json:"text"`
}

// reviewCount is what the card of a review says.
type reviewCount struct {
	Comments int `json:"comments"`
	Files    int `json:"files"`
}

var (
	errEmptyReview = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "Write a comment or a summary first."}
	errReviewLines = &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "The lines of a comment are not in order."}
)

// reviewPrompt is the one prompt that carries all comments of a review.
func reviewPrompt(summary string, comments []ReviewComment) string {
	var b strings.Builder
	b.WriteString("Review of your changes. Address every comment below.")
	if summary = strings.TrimSpace(summary); summary != "" {
		b.WriteString("\n\n" + summary)
	}
	for i, c := range comments {
		// A file name may hold anything; it must not look like text of the member.
		path := strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || r == '`' {
				return '?'
			}
			return r
		}, c.Path)
		lines := fmt.Sprintf("line %d", c.Line)
		if c.EndLine > c.Line {
			lines = fmt.Sprintf("lines %d to %d", c.Line, c.EndLine)
		}
		if c.Side == "old" {
			lines += " before your change"
		}
		fmt.Fprintf(&b, "\n\n%d. `%s`, %s:\n", i+1, path, lines)
		if excerpt := strings.TrimRight(c.Excerpt, "\r\n"); strings.TrimSpace(excerpt) != "" {
			fence := "```"
			for strings.Contains(excerpt, fence) {
				fence += "`"
			}
			b.WriteString(fence + "\n" + excerpt + "\n" + fence + "\n")
		}
		b.WriteString(strings.TrimSpace(c.Text))
	}
	return b.String()
}

// Review sends comments on lines to the session's agent as one prompt.
func (s *Service) Review(ctx context.Context, id, summary string, comments []ReviewComment, byDevice string) (int64, error) {
	if strings.TrimSpace(summary) == "" && len(comments) == 0 {
		return 0, errEmptyReview
	}
	files := map[string]bool{}
	for _, c := range comments {
		if c.EndLine < c.Line || strings.TrimSpace(c.Text) == "" {
			return 0, errReviewLines
		}
		files[c.Path] = true
	}
	return s.promptWith(ctx, id, promptSpec{
		text: reviewPrompt(summary, comments), byDevice: byDevice, review: &reviewCount{len(comments), len(files)},
	})
}

func (s *Service) handleReview(ctx context.Context, req *rpc.Request) (any, error) {
	v, c, err := s.target(ctx, req, itsMember)
	if err != nil {
		return nil, err
	}
	var p struct {
		Summary  string          `json:"summary"`
		Comments []ReviewComment `json:"comments"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return nil, errParams
	}
	if err := s.notLanding(ctx, v.ID); err != nil {
		return nil, err
	}
	device, err := s.callerDevice(ctx, c)
	if err != nil {
		return nil, err
	}
	seq, err := s.Review(ctx, v.ID, p.Summary, p.Comments, device)
	if err != nil {
		return nil, err
	}
	return struct {
		Seq int64 `json:"seq"`
	}{seq}, nil
}
