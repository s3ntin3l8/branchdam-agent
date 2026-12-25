package xmpsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/s3ntin3l8/branchdam-agent/internal/exiftool"
)

// Values is what one sidecar says about its file.
type Values struct {
	Rating     int    `json:"rating,omitempty"`
	Pick       string `json:"pick,omitempty"`
	ColorLabel string `json:"colorLabel,omitempty"`
	// Edited is set when the sidecar carries lc:settings.
	Edited bool `json:"edited,omitempty"`
}

// Reader reads one sidecar. It must not change the file.
type Reader interface {
	Read(ctx context.Context, path string) (Values, error)
}

// ExiftoolReader reads sidecars through a pooled exiftool.
type ExiftoolReader struct{ Pool *exiftool.Pool }

var errNotXMP = errors.New("not a readable XMP file")

// Read runs exiftool on path. An empty, truncated or non-XMP file is an
// error, so a half-written sidecar never reads as "no values".
func (r ExiftoolReader) Read(ctx context.Context, path string) (Values, error) {
	args := []string{"-j", "-n", "-G"}
	if exiftool.NeedsSeparator(path) {
		args = append(args, "--")
	}
	out, err := r.Pool.Execute(ctx, append(args, path))
	if err != nil {
		return Values{}, err
	}
	var rows []map[string]any
	if err := json.Unmarshal(out, &rows); err != nil || len(rows) == 0 {
		return Values{}, fmt.Errorf("parse exiftool output: %w", errNotXMP)
	}
	return parseValues(rows[0])
}

func parseValues(row map[string]any) (Values, error) {
	text := func(key string) string {
		if v, ok := row[key]; ok && v != nil {
			return strings.TrimSpace(fmt.Sprint(v))
		}
		return ""
	}
	if text("File:FileType") != "XMP" || text("ExifTool:Error") != "" || strings.Contains(text("ExifTool:Warning"), "XMP") {
		return Values{}, errNotXMP
	}
	var v Values
	rating, err := strconv.ParseFloat(text("XMP:Rating"), 64)
	if err != nil {
		rating = 0
	}
	if rating >= 1 && rating <= 5 {
		v.Rating = int(rating)
	}
	// lc:flag, "none" included, wins over the older Rating -1 convention.
	switch flag := strings.ToLower(text("XMP:Flag")); flag {
	case "pick", "reject":
		v.Pick = flag
	case "none":
	default:
		if rating == -1 {
			v.Pick = "reject"
		}
	}
	for _, label := range []string{"Red", "Yellow", "Green", "Blue", "Purple"} {
		if strings.EqualFold(text("XMP:Label"), label) {
			v.ColorLabel = label
		}
	}
	v.Edited = text("XMP:Settings") != ""
	return v, nil
}
