package luminar

import (
	"context"
	"database/sql"
	"fmt"
	"path"
)

// AnnotationQuery reads one row per non-deleted catalog image with the
// per-image state a catalog snapshot carries. It shares DefaultCatalogQuery's
// image/path/volume joins (and its one-row-per-image guarantee) and adds the
// image_user_attributes columns marker, rating, color and edit_date_int_64, plus
// the guid of the image's current history state (the row of
// image_history_state_proxy with current = 1; the highest proxy id wins if a
// catalog ever holds two). The guid names the History/<guid> JSON file the
// edit tools are read from. The query is not overridable by --query-file: that
// flag corrects which images the catalog exposes for pairing, and the column
// meanings below are fixed to db_version 155.
//
// Column shape, in order (10 columns): image_id, volume_mount, dir_path,
// file_name, trashed, marker, rating, color, edit_date, history_guid.
const AnnotationQuery = `
SELECT
    CAST(i._id_int_64 AS TEXT)                                                             AS image_id,
    COALESCE(json_extract(NULLIF(v.info_wide_ch, ''), '$.kMountPointSerializationKey'), '') AS volume_mount,
    p.path_wide_ch                                                                          AS dir_path,
    i.path_wide_ch                                                                          AS file_name,
    COALESCE(ua.trash_bool, 0)                                                              AS trashed,
    COALESCE(ua.marker, 0)                                                                  AS marker,
    COALESCE(ua.rating, 0)                                                                  AS rating,
    COALESCE(ua.color, 0)                                                                   AS color,
    COALESCE(ua.edit_date_int_64, 0)                                                        AS edit_date,
    COALESCE((
        SELECT s.guid_wide_ch
        FROM image_history_state_proxy h
        JOIN img_history_states s ON s._id_int_64 = h._state_id_int_64
        WHERE h._image_id_int_64 = i._id_int_64 AND h.current = 1
        ORDER BY h._id_int_64 DESC LIMIT 1
    ), '')                                                                                  AS history_guid
FROM images i
JOIN paths_images pi ON pi._val_id_int_64 = i._id_int_64
    AND pi._key_id_int_64 = (
        SELECT MIN(pi2._key_id_int_64) FROM paths_images pi2 WHERE pi2._val_id_int_64 = i._id_int_64
    )
JOIN paths p         ON p._id_int_64      = pi._key_id_int_64
JOIN volumes v       ON v._id_int_64      = p.volume_id_int_64
LEFT JOIN image_user_attributes ua ON ua._out_id_int_64 = i._id_int_64
WHERE i.marked_to_delete_bool = 0
  AND i.deleted_at_int_64     = 0
  AND p.marked_to_delete_bool = 0
  AND v.marked_to_delete_bool = 0
ORDER BY i._id_int_64
`

// CatalogAnnotation is one image's rating, flag, colour label and edit state
// as the catalog stores it, already mapped to the wire vocabulary.
type CatalogAnnotation struct {
	ImageID     string
	VolumeMount string
	DirPath     string
	FileName    string
	Trashed     bool
	Rating      int    // 0 (none) to 5
	Pick        string // "pick", "reject" or ""
	ColorLabel  string // "Red", "Yellow", "Green", "Blue", "Purple" or ""
	EditedAt    int64  // unix seconds; 0 when never edited
	HistoryGUID string // current history state's guid; "" when none
}

// FullPath mirrors CatalogImage.FullPath.
func (a CatalogAnnotation) FullPath() (string, bool) {
	if a.VolumeMount == "" {
		return "", false
	}
	return path.Join(a.VolumeMount, a.DirPath, a.FileName), true
}

// HasAnnotation reports whether the image may carry something worth sending;
// an edit date still has to pass readEdit.
func (a CatalogAnnotation) HasAnnotation() bool {
	return a.Rating > 0 || a.Pick != "" || a.ColorLabel != "" || a.EditedAt > 0
}

// pickFromMarker maps image_user_attributes.marker: 0 none, 1 pick, 2 reject.
// Inferred, not documented: in the verified catalog 98 of the 99 trashed
// images have marker 2, and the rows still at the schema default 0 are the
// newest imports.
func pickFromMarker(marker int64) string {
	switch marker {
	case 1:
		return "pick"
	case 2:
		return "reject"
	}
	return ""
}

// colorLabelFromCode maps image_user_attributes.color: 1 red, 2 yellow, 3
// green, 4 blue, 5 purple. The mapping comes from the schema; no labelled image
// was in the verified catalog.
func colorLabelFromCode(code int64) string {
	switch code {
	case 1:
		return "Red"
	case 2:
		return "Yellow"
	case 3:
		return "Green"
	case 4:
		return "Blue"
	case 5:
		return "Purple"
	}
	return ""
}

// Annotations reads every non-deleted image's annotation state. A value the
// mapping does not know (a rating outside 0..5, an unknown marker or colour
// code) reads as none rather than failing the pass: sending nothing for a
// field is safe, sending a guess is not.
func (c *Catalog) Annotations(ctx context.Context) ([]CatalogAnnotation, error) {
	rows, err := c.db.QueryContext(ctx, AnnotationQuery)
	if err != nil {
		return nil, fmt.Errorf("luminar: run annotation query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []CatalogAnnotation
	for rows.Next() {
		var (
			a                                    CatalogAnnotation
			volumeMount                          sql.NullString
			trashed, marker, rating, color, edit sql.NullInt64
			historyGUID                          sql.NullString
		)
		if err := rows.Scan(&a.ImageID, &volumeMount, &a.DirPath, &a.FileName, &trashed, &marker, &rating, &color, &edit, &historyGUID); err != nil {
			return nil, fmt.Errorf("luminar: scan annotation row: %w", err)
		}
		if a.FileName == "" {
			return nil, fmt.Errorf("luminar: annotation query returned an empty file_name (row image_id=%q) -- likely a schema mismatch, see docs/luminar-catalog.md", a.ImageID)
		}
		a.VolumeMount = volumeMount.String
		a.Trashed = trashed.Int64 != 0
		a.Pick = pickFromMarker(marker.Int64)
		a.ColorLabel = colorLabelFromCode(color.Int64)
		if rating.Int64 > 0 && rating.Int64 <= 5 {
			a.Rating = int(rating.Int64)
		}
		if edit.Int64 > 0 {
			a.EditedAt = edit.Int64
		}
		a.HistoryGUID = historyGUID.String
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("luminar: iterate annotation rows: %w", err)
	}
	return out, nil
}
