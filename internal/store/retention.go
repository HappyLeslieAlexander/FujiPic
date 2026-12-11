package store

import (
	"context"
	"strings"
)

const pruneBatchLimit = 500

type previewTarget struct {
	dirSlash string
	filePart string
}

type purgeMatcher struct {
	seenPaths          map[string]struct{}
	exactByBase        map[string][]string
	previewByFirstDash map[string][]previewTarget
}

func newPurgeMatcher() *purgeMatcher {
	return &purgeMatcher{
		seenPaths:          make(map[string]struct{}),
		exactByBase:        make(map[string][]string),
		previewByFirstDash: make(map[string][]previewTarget),
	}
}

func (m *purgeMatcher) add(rawURL string) {
	urlPath := extractURLPath(rawURL)
	if urlPath == "" {
		return
	}
	if _, ok := m.seenPaths[urlPath]; ok {
		return
	}
	m.seenPaths[urlPath] = struct{}{}

	lastSlash := strings.LastIndexByte(urlPath, '/')
	dirSlash := urlPath[:lastSlash+1]
	filePart := urlPath[lastSlash+1:]
	m.exactByBase[filePart] = append(m.exactByBase[filePart], urlPath)

	if len(urlPath) > 13 && strings.HasSuffix(urlPath, ".preview.png") {
		if dash := strings.IndexByte(filePart, '-'); dash >= 0 {
			prefix := filePart[:dash]
			m.previewByFirstDash[prefix] = append(m.previewByFirstDash[prefix], previewTarget{
				dirSlash: dirSlash,
				filePart: filePart,
			})
		}
	}
}

func (m *purgeMatcher) matches(objectKey string) bool {
	if objectKey == "" || len(m.seenPaths) == 0 {
		return false
	}
	keyBase := objectKey
	if idx := strings.LastIndexByte(objectKey, '/'); idx >= 0 {
		keyBase = objectKey[idx+1:]
	}
	for _, urlPath := range m.exactByBase[keyBase] {
		if len(urlPath) >= len(objectKey)+1 &&
			urlPath[len(urlPath)-len(objectKey)-1] == '/' &&
			urlPath[len(urlPath)-len(objectKey):] == objectKey {
			return true
		}
	}

	stem := objectKey
	if lastDot := strings.LastIndexByte(objectKey, '.'); lastDot > 0 &&
		strings.IndexByte(objectKey[lastDot+1:], '/') < 0 &&
		objectKey[lastDot-1] != '/' {
		stem = objectKey[:lastDot]
	}
	var stemDir, stemBase string
	if sSlash := strings.LastIndexByte(stem, '/'); sSlash >= 0 {
		stemDir = stem[:sSlash]
		stemBase = stem[sSlash+1:]
	} else {
		stemBase = stem
	}
	if stemBase == "" {
		return false
	}
	dashPrefix := stemBase
	if dash := strings.IndexByte(stemBase, '-'); dash >= 0 {
		dashPrefix = stemBase[:dash]
	}
	for _, p := range m.previewByFirstDash[dashPrefix] {
		if len(p.filePart) <= len(stemBase)+13 {
			continue
		}
		if !strings.HasPrefix(p.filePart, stemBase) || p.filePart[len(stemBase)] != '-' {
			continue
		}
		if stemDir != "" {
			if len(p.dirSlash) <= len(stemDir)+1 {
				continue
			}
			// p.dirSlash always ends with '/'.
			start := len(p.dirSlash) - len(stemDir) - 2
			if p.dirSlash[start] != '/' || p.dirSlash[start+1:len(p.dirSlash)-1] != stemDir {
				continue
			}
		}
		return true
	}
	return false
}

func extractURLPath(rawURL string) string {
	if idx := strings.Index(rawURL, "://"); idx >= 0 {
		rest := rawURL[idx+3:]
		slash := strings.IndexByte(rest, '/')
		if slash < 0 {
			return ""
		}
		return rest[slash:]
	}
	if slash := strings.IndexByte(rawURL, '/'); slash >= 0 {
		return rawURL[slash:]
	}
	return ""
}

// Retain audit history for 90 days and tombstones for 30 days. Limit each sweep
// to 500 rows; never age out a failed storage deletion or CDN purge obligation.
func (s *Store) PruneHistory(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM audit_logs WHERE id IN (SELECT id FROM audit_logs WHERE created_at<? ORDER BY created_at LIMIT 500)`, now()-90*86400); err != nil {
		return err
	}

	cutoff := now() - 30*86400

	// Read cdn_purges and candidate tombstones without holding SQLite's write lock
	// so large purge backlogs cannot starve concurrent writers past busy_timeout.
	purgeRows, err := s.db.QueryContext(ctx, `SELECT url FROM cdn_purges`)
	if err != nil {
		return err
	}
	matcher := newPurgeMatcher()
	for purgeRows.Next() {
		var rawURL string
		if err := purgeRows.Scan(&rawURL); err != nil {
			purgeRows.Close()
			return err
		}
		matcher.add(rawURL)
	}
	if err := purgeRows.Err(); err != nil {
		purgeRows.Close()
		return err
	}
	if err := purgeRows.Close(); err != nil {
		return err
	}

	candRows, err := s.db.QueryContext(ctx, `
		SELECT i.id, i.object_key
		FROM images i
		WHERE i.deleted_at < ?
		  AND NOT EXISTS(SELECT 1 FROM media_jobs WHERE image_id = i.id)
		  AND NOT EXISTS(SELECT 1 FROM pending_deletes WHERE object_key = i.object_key)
		ORDER BY i.deleted_at`, cutoff)
	if err != nil {
		return err
	}
	deleteIDs := make([]string, 0, pruneBatchLimit)
	for candRows.Next() {
		var id, objectKey string
		if err := candRows.Scan(&id, &objectKey); err != nil {
			candRows.Close()
			return err
		}
		if matcher.matches(objectKey) {
			continue
		}
		deleteIDs = append(deleteIDs, id)
		if len(deleteIDs) == pruneBatchLimit {
			break
		}
	}
	if err := candRows.Err(); err != nil {
		candRows.Close()
		return err
	}
	if err := candRows.Close(); err != nil {
		return err
	}
	if len(deleteIDs) == 0 {
		return nil
	}

	var b strings.Builder
	b.Grow(220 + len(deleteIDs)*2)
	b.WriteString(`DELETE FROM images WHERE id IN (`)
	args := make([]any, 0, len(deleteIDs)+1)
	for i, id := range deleteIDs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
		args = append(args, id)
	}
	b.WriteString(`) AND deleted_at < ? AND NOT EXISTS(SELECT 1 FROM media_jobs WHERE image_id = images.id) AND NOT EXISTS(SELECT 1 FROM pending_deletes WHERE object_key = images.object_key)`)
	args = append(args, cutoff)
	_, err = s.db.ExecContext(ctx, b.String(), args...)
	return err
}
