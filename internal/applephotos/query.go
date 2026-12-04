package applephotos

// SchemaMappingVersion is stamped into every emitted edge's evidenceJson. It
// names the Photos model version DefaultLibraryQuery and the render-path
// rule were verified against (PLModelVersion 19607, macOS 26.6.2 -- see
// docs/apple-photos-library.md). Bump it whenever DefaultLibraryQuery or
// the path rules change in a way that could change which edges get emitted,
// so a later data-correction migration can find every edge one mapping
// version produced.
const SchemaMappingVersion = "photos-model19607"

// RequiredColumns lists every table and column DefaultLibraryQuery and
// LivePhotoQuery read. Open checks each one with PRAGMA table_info before
// running either query, and DumpSchema reports their presence for
// -dump-schema. Keep this in step with both queries: a column a query uses
// but this list omits
// turns a schema change into an opaque SQL prepare error instead of an
// error naming the missing column.
var RequiredColumns = []TableColumns{
	{Table: "ZASSET", Columns: []string{
		"Z_PK", "ZUUID", "ZDIRECTORY", "ZFILENAME", "ZKIND", "ZDATECREATED",
		"ZADJUSTMENTSSTATE", "ZTRASHEDSTATE", "ZHIDDEN", "ZBUNDLESCOPE",
		"ZKINDSUBTYPE", "ZMEDIAGROUPUUID",
	}},
	{Table: "ZADDITIONALASSETATTRIBUTES", Columns: []string{
		"ZASSET", "ZORIGINALFILENAME", "ZEDITORBUNDLEID",
	}},
	{Table: "ZINTERNALRESOURCE", Columns: []string{
		"ZASSET", "ZRESOURCETYPE", "ZDATASTORESUBTYPE", "ZVERSION", "ZRECIPEID",
		"ZLOCALAVAILABILITY", "ZDATALENGTH",
	}},
}

// TableColumns names one table and the columns of it the query reads.
type TableColumns struct {
	Table   string
	Columns []string
}

// DefaultLibraryQuery returns one row per edited photo in the user's own
// library (ZBUNDLESCOPE = 0, so iCloud Shared Album assets are excluded;
// ZKIND = 0, photos only; ZADJUSTMENTSSTATE != 0, edited).
//
// VERIFIED against a copy of a real library: macOS 26.6.2 (25G83), Photos
// PLModelVersion 19607, LibrarySchemaVersion 5001, 2026-12-04 -- see
// docs/apple-photos-library.md.
//
// Every joined table is read through an aggregated (GROUP BY ZASSET)
// subquery, so the outer query can never fan out (one asset always yields
// exactly one row, even if a schema change ever allowed several
// ZADDITIONALASSETATTRIBUTES rows per asset) or drop an asset that lacks a
// joined row.
//
// ZINTERNALRESOURCE stores no path. It is read only for two facts per
// asset:
//   - the original master: ZDATASTORESUBTYPE=1, ZVERSION=0, ZRECIPEID=0,
//     ZRESOURCETYPE 0 (photo) or 1 (video). Its row count and whether any
//     is local (ZLOCALAVAILABILITY=1).
//   - the full-size edited render: ZRESOURCETYPE=0, ZDATASTORESUBTYPE=2,
//     ZVERSION=2. Selected by those three columns, not by ZRECIPEID, which
//     may vary by size. Its row count, whether it is local, and its
//     ZDATALENGTH (the render file's size when the count is 1).
//
// A count other than exactly 1 is a counted skip in Syncer, never a guess.
//
// Column shape EditedAssets requires, in order (13 columns): uuid,
// directory, filename, original_filename, date_created, trashed, hidden,
// editor_bundle_id, master_count, master_local, render_count, render_local,
// render_length.
const DefaultLibraryQuery = `
SELECT
    a.ZUUID                                   AS uuid,
    COALESCE(a.ZDIRECTORY, '')                AS directory,
    COALESCE(a.ZFILENAME, '')                 AS filename,
    COALESCE(aa.ZORIGINALFILENAME, '')        AS original_filename,
    COALESCE(a.ZDATECREATED, 0)               AS date_created,
    COALESCE(a.ZTRASHEDSTATE, 0)              AS trashed,
    COALESCE(a.ZHIDDEN, 0)                    AS hidden,
    COALESCE(aa.ZEDITORBUNDLEID, '')          AS editor_bundle_id,
    COALESCE(m.n, 0)                          AS master_count,
    COALESCE(m.local, 0)                      AS master_local,
    COALESCE(r.n, 0)                          AS render_count,
    COALESCE(r.local, 0)                      AS render_local,
    COALESCE(r.length, 0)                     AS render_length
FROM ZASSET a
LEFT JOIN (
    SELECT ZASSET,
           MAX(ZORIGINALFILENAME)                            AS ZORIGINALFILENAME,
           MAX(ZEDITORBUNDLEID)                              AS ZEDITORBUNDLEID
    FROM ZADDITIONALASSETATTRIBUTES
    GROUP BY ZASSET
) aa ON aa.ZASSET = a.Z_PK
LEFT JOIN (
    SELECT ZASSET,
           COUNT(*)                                          AS n,
           MAX(CASE WHEN ZLOCALAVAILABILITY = 1 THEN 1 ELSE 0 END) AS local
    FROM ZINTERNALRESOURCE
    WHERE ZDATASTORESUBTYPE = 1 AND ZVERSION = 0 AND ZRECIPEID = 0
      AND ZRESOURCETYPE IN (0, 1)
    GROUP BY ZASSET
) m ON m.ZASSET = a.Z_PK
LEFT JOIN (
    SELECT ZASSET,
           COUNT(*)                                          AS n,
           MAX(CASE WHEN ZLOCALAVAILABILITY = 1 THEN 1 ELSE 0 END) AS local,
           MAX(ZDATALENGTH)                                  AS length
    FROM ZINTERNALRESOURCE
    WHERE ZRESOURCETYPE = 0 AND ZDATASTORESUBTYPE = 2 AND ZVERSION = 2
    GROUP BY ZASSET
) r ON r.ZASSET = a.Z_PK
WHERE a.ZBUNDLESCOPE = 0
  AND a.ZKIND = 0
  AND a.ZADJUSTMENTSSTATE != 0
ORDER BY a.Z_PK
`

// LivePhotoQuery returns one row per Live Photo in the user's own library
// (ZBUNDLESCOPE = 0; ZKIND = 0, photo; ZKINDSUBTYPE = 2, Live Photo),
// edited or not: both halves' originals are stored unchanged either way.
//
// VERIFIED against the same library copy as DefaultLibraryQuery (Photos
// PLModelVersion 19607, macOS 26.6.2, 2026-12-04) -- see
// docs/apple-photos-library.md, "Live Photos". Only Live Photos had
// ZMEDIAGROUPUUID set; it rides in the evidence and is never filtered on.
//
// As in DefaultLibraryQuery, each ZINTERNALRESOURCE fact is read through an
// aggregated (GROUP BY ZASSET) subquery, so an asset never fans out and is
// never dropped for lacking a resource row:
//   - the still's master: ZRESOURCETYPE=0, ZDATASTORESUBTYPE=1, ZVERSION=0.
//     Its row count and whether any is local. Unlike DefaultLibraryQuery's
//     master subquery, this deliberately has no ZRECIPEID = 0 filter: the
//     verified Live Photo layout pins the still's master by type, subtype and
//     version only, and its recipe id was not recorded. If a second matching
//     row ever appears, still_count becomes 2 and Syncer counts the pair as
//     LiveStillMissing rather than guessing; add the filter only once a real
//     library shows the still's master carries ZRECIPEID=0.
//   - the video half: ZRESOURCETYPE=3, ZDATASTORESUBTYPE=18, ZVERSION=0.
//     Its row count, whether it is local, and its ZDATALENGTH (the .mov's
//     size when the count is 1). The non-local video derivatives (type 3,
//     subtype 6 or 7) never match.
//
// A count other than exactly 1 is a counted skip in Syncer, never a guess.
//
// Column shape LivePhotoAssets requires, in order (12 columns): uuid,
// directory, filename, original_filename, media_group_uuid, trashed,
// hidden, still_count, still_local, video_count, video_local, video_length.
const LivePhotoQuery = `
SELECT
    a.ZUUID                                   AS uuid,
    COALESCE(a.ZDIRECTORY, '')                AS directory,
    COALESCE(a.ZFILENAME, '')                 AS filename,
    COALESCE(aa.ZORIGINALFILENAME, '')        AS original_filename,
    COALESCE(a.ZMEDIAGROUPUUID, '')           AS media_group_uuid,
    COALESCE(a.ZTRASHEDSTATE, 0)              AS trashed,
    COALESCE(a.ZHIDDEN, 0)                    AS hidden,
    COALESCE(m.n, 0)                          AS still_count,
    COALESCE(m.local, 0)                      AS still_local,
    COALESCE(v.n, 0)                          AS video_count,
    COALESCE(v.local, 0)                      AS video_local,
    COALESCE(v.length, 0)                     AS video_length
FROM ZASSET a
LEFT JOIN (
    SELECT ZASSET,
           MAX(ZORIGINALFILENAME)                            AS ZORIGINALFILENAME
    FROM ZADDITIONALASSETATTRIBUTES
    GROUP BY ZASSET
) aa ON aa.ZASSET = a.Z_PK
LEFT JOIN (
    SELECT ZASSET,
           COUNT(*)                                          AS n,
           MAX(CASE WHEN ZLOCALAVAILABILITY = 1 THEN 1 ELSE 0 END) AS local
    FROM ZINTERNALRESOURCE
    WHERE ZRESOURCETYPE = 0 AND ZDATASTORESUBTYPE = 1 AND ZVERSION = 0
    GROUP BY ZASSET
) m ON m.ZASSET = a.Z_PK
LEFT JOIN (
    SELECT ZASSET,
           COUNT(*)                                          AS n,
           MAX(CASE WHEN ZLOCALAVAILABILITY = 1 THEN 1 ELSE 0 END) AS local,
           MAX(ZDATALENGTH)                                  AS length
    FROM ZINTERNALRESOURCE
    WHERE ZRESOURCETYPE = 3 AND ZDATASTORESUBTYPE = 18 AND ZVERSION = 0
    GROUP BY ZASSET
) v ON v.ZASSET = a.Z_PK
WHERE a.ZBUNDLESCOPE = 0
  AND a.ZKIND = 0
  AND a.ZKINDSUBTYPE = 2
ORDER BY a.Z_PK
`
