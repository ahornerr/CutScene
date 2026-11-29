package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/LukeHagar/plexgo/models/components"
)

const (
	subtitleCueMaxEntries          = 100000
	subtitleCueMaxBytes            = 8 << 20
	subtitleCueGlobalBytes         = 256 << 20
	subtitleCueGlobalRows          = 1000
	subtitleCueReadTimeout         = 250 * time.Millisecond
	subtitleCueWriteTimeout        = 2 * time.Second
	subtitleCueAdmissionLock int64 = 748238520
)

// subtitleCueRevision returns an empty string for an ineligible track.
func subtitleCueRevision(metadata *components.Metadata, media *components.Media, part *components.Part, publicIndex int) string {
	if metadata == nil || media == nil || part == nil || media.ID <= 0 || part.ID <= 0 {
		return ""
	}
	source, err := selectSubtitleSource(part.Stream, publicIndex)
	if err != nil || !isSupportedTextSubtitle(source) {
		return ""
	}
	plans := enumerateSubtitleTrackPlans(part.Stream)
	if publicIndex < 0 || publicIndex >= len(plans) {
		return ""
	}
	stream := plans[publicIndex].Raw
	// JSON provides unambiguous field boundaries; only the resulting digest is persisted.
	data, err := json.Marshal(struct {
		Version                                     string
		Source                                      string
		StreamID                                    int
		StreamIndex                                 *int
		PublicIndex, EmbeddedIndex                  int
		External                                    bool
		Key, Codec                                  string
		Format, Language, LanguageCode, LanguageTag *string
		EmbeddedInVideo                             *string
	}{
		"subtitle-cues-v1", subtitleSourceRevision(metadata, media.ID, part.ID),
		stream.ID, stream.Index, publicIndex, source.EmbeddedIndex, source.External,
		stream.Key, stream.Codec, stream.Format, stream.Language, stream.LanguageCode,
		stream.LanguageTag, stream.EmbeddedInVideo,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (a *Application) subtitleCueStoreKey(ctx context.Context, ratingKey string, metadata *components.Metadata, media *components.Media, part *components.Part, publicIndex int) (string, string, bool) {
	if a == nil || a.subtitleSearch == nil || a.subtitleSearch.pool == nil || strings.TrimSpace(a.machineIdentifier) == "" || strings.TrimSpace(ratingKey) == "" {
		return "", "", false
	}
	token := AuthTokenFromContext(ctx)
	if token == nil || strings.TrimSpace(*token) == "" {
		return "", "", false
	}
	caller, err := subtitleCallerID(ctx)
	if err != nil || !strings.HasPrefix(caller, "plex-user:") || strings.TrimSpace(strings.TrimPrefix(caller, "plex-user:")) == "" {
		return "", "", false
	}
	revision := subtitleCueRevision(metadata, media, part, publicIndex)
	return caller, revision, revision != ""
}

// subtitleCuesPresent checks only indexed metadata, without fetching or decoding
// the cue payload. known is false when the cache cannot be consulted.
func (a *Application) subtitleCuesPresent(ctx context.Context, ratingKey string, metadata *components.Metadata, media *components.Media, part *components.Part, publicIndex int) (present, known bool) {
	caller, revision, ok := a.subtitleCueStoreKey(ctx, ratingKey, metadata, media, part, publicIndex)
	if !ok {
		return false, false
	}
	ctx, cancel := context.WithTimeout(ctx, subtitleCueReadTimeout)
	defer cancel()
	err := a.subtitleSearch.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM subtitle_cue_cache
WHERE machine_identifier=$1 AND caller_id=$2 AND rating_key=$3 AND media_id=$4 AND part_id=$5
AND subtitle_index=$6 AND revision=$7 AND stored_at > NOW() - INTERVAL '30 days'
AND logical_bytes > 0 AND logical_bytes <= $8 AND octet_length(cues) <= $8)`,
		a.machineIdentifier, caller, ratingKey, media.ID, part.ID, publicIndex, revision, subtitleCueMaxBytes).Scan(&present)
	return present, err == nil
}

// subtitleCueBackfillNeeded returns true when an unchanged track is absent from
// subtitle_cue_cache AND the global cache still has headroom below its row and
// byte limits. Skipping backfill once the cache is full prevents rescans of
// libraries with >1,000 tracks from evicting and re-extracting every track in a
// perpetual thrashing loop.
func (a *Application) subtitleCueBackfillNeeded(ctx context.Context, ratingKey string, metadata *components.Metadata, media *components.Media, part *components.Part, publicIndex int) bool {
	present, known := a.subtitleCuesPresent(ctx, ratingKey, metadata, media, part, publicIndex)
	if !known || present {
		return false
	}
	capCtx, cancel := context.WithTimeout(ctx, subtitleCueReadTimeout)
	defer cancel()
	var rows int
	var totalBytes int64
	err := a.subtitleSearch.pool.QueryRow(capCtx, `SELECT COUNT(*), COALESCE(SUM(logical_bytes), 0) FROM subtitle_cue_cache WHERE stored_at > NOW() - INTERVAL '30 days'`).Scan(&rows, &totalBytes)
	if err != nil {
		return false
	}
	return rows < subtitleCueGlobalRows && totalBytes < subtitleCueGlobalBytes
}

// Call only after authorizing the caller for this exact media source.
func (a *Application) readStoredSubtitleCues(ctx context.Context, ratingKey string, metadata *components.Metadata, media *components.Media, part *components.Part, publicIndex int) ([]SubtitleEntry, bool) {
	caller, revision, ok := a.subtitleCueStoreKey(ctx, ratingKey, metadata, media, part, publicIndex)
	if !ok {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, subtitleCueReadTimeout)
	defer cancel()
	var data []byte
	err := a.subtitleSearch.pool.QueryRow(ctx, `SELECT cues FROM subtitle_cue_cache
WHERE machine_identifier=$1 AND caller_id=$2 AND rating_key=$3 AND media_id=$4 AND part_id=$5
AND subtitle_index=$6 AND revision=$7 AND stored_at > NOW() - INTERVAL '30 days'
AND logical_bytes <= $8 AND octet_length(cues) <= $8`,
		a.machineIdentifier, caller, ratingKey, media.ID, part.ID, publicIndex, revision, subtitleCueMaxBytes).Scan(&data)
	if err != nil {
		return nil, false
	}
	var entries []SubtitleEntry
	if json.Unmarshal(data, &entries) != nil || entries == nil || len(entries) > subtitleCueMaxEntries {
		return nil, false
	}
	return entries, true
}

// Call only after authorizing the caller and successfully fetching the complete track.
func (a *Application) storeSubtitleCues(ctx context.Context, ratingKey string, metadata *components.Metadata, media *components.Media, part *components.Part, publicIndex int, entries []SubtitleEntry) {
	caller, revision, ok := a.subtitleCueStoreKey(ctx, ratingKey, metadata, media, part, publicIndex)
	if !ok || len(entries) > subtitleCueMaxEntries {
		return
	}
	textBytes := 0
	for _, entry := range entries {
		if len(entry.Text) > subtitleCueMaxBytes-textBytes {
			return
		}
		textBytes += len(entry.Text)
	}
	if entries == nil {
		entries = []SubtitleEntry{}
	}
	data, err := json.Marshal(entries)
	if err != nil || len(data) > subtitleCueMaxBytes {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, subtitleCueWriteTimeout)
	defer cancel()
	tx, err := a.subtitleSearch.pool.Begin(ctx)
	if err != nil {
		return
	}
	defer tx.Rollback(context.Background())
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, subtitleCueAdmissionLock); err != nil {
		return
	}
	if _, err = tx.Exec(ctx, `DELETE FROM subtitle_cue_cache WHERE stored_at <= NOW() - INTERVAL '30 days'`); err != nil {
		return
	}
	_, err = tx.Exec(ctx, `INSERT INTO subtitle_cue_cache
(machine_identifier,caller_id,rating_key,media_id,part_id,subtitle_index,revision,cues,logical_bytes,stored_at)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,NOW())
ON CONFLICT (machine_identifier,caller_id,rating_key,media_id,part_id,subtitle_index)
DO UPDATE SET revision=EXCLUDED.revision,cues=EXCLUDED.cues,logical_bytes=EXCLUDED.logical_bytes,stored_at=EXCLUDED.stored_at`,
		a.machineIdentifier, caller, ratingKey, media.ID, part.ID, publicIndex, revision, data, len(data))
	if err != nil {
		return
	}
	// Admission and eviction are serialized across processes. Retain the newest
	// rows within both budgets, counting the encoded payload as logical size.
	_, err = tx.Exec(ctx, `DELETE FROM subtitle_cue_cache WHERE ctid IN (
SELECT ctid FROM (
 SELECT ctid, row_number() OVER (ORDER BY stored_at DESC, ctid DESC) AS n,
 sum(logical_bytes) OVER (ORDER BY stored_at DESC, ctid DESC) AS bytes
 FROM subtitle_cue_cache
) ranked WHERE n > $1 OR bytes > $2)`, subtitleCueGlobalRows, subtitleCueGlobalBytes)
	if err == nil {
		_ = tx.Commit(ctx)
	}
}
