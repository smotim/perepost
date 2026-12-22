package store

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/smotim/perepost/internal/post"
)

// Reroute fits the queue to the routes of this start. A post belongs to the
// channels that were its destinations when it came. Those added since do not
// get it, unless they have replaced all the former ones. What still waits for a
// channel that is gone fails and is to be reported: Redeliver can bring it back
// together with the channel.
func (s *Store) Reroute(ctx context.Context, routes map[post.Key][]post.Key) error {
	pairs := [][2]string{}
	for source, destinations := range routes {
		for _, dst := range destinations {
			pairs = append(pairs, [2]string{source.String(), dst.String()})
		}
	}
	list, _ := json.Marshal(pairs) // strings always marshal
	// Nobody takes the posts of a source without routes out of the queue.
	const orphaned = `source NOT IN (SELECT source FROM fresh)
		AND EXISTS (SELECT 1 FROM deliveries d WHERE d.source = inbox.source AND d.post = inbox.post)`

	return failure(s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			CREATE TEMP TABLE fresh AS
			SELECT json_extract(value, '$[0]') AS source, json_extract(value, '$[1]') AS destination FROM json_each(?)
		`, string(list)); err != nil {
			return err
		}

		return execAll(ctx, tx, []string{
			splitLateParts,
			// Echoes of perepost's own messages and edits wait for nobody.
			`CREATE TEMP TABLE waiting AS
			WITH queued AS (
				SELECT place, source, post, iif(post GLOB 'change:*' AND json_valid(text), json_extract(text, '$.Mid'), mid) AS mid
				FROM (SELECT rowid AS place, source, post, mid, CAST(payload AS TEXT) AS text FROM inbox WHERE payload IS NOT NULL)
			)
			SELECT min(place) AS place, queued.source, queued.post, nullif(original.post, queued.post) AS root,
				(queued.source, queued.post) IN (SELECT source, post FROM kept) AS returned
			FROM queued LEFT JOIN inbox AS original ON original.source = queued.source AND original.mid = queued.mid
			WHERE NOT EXISTS (SELECT 1 FROM published WHERE channel = queued.source AND mid = queued.mid)
			GROUP BY queued.source, queued.post`,
			// A post returned by Redeliver has been in the channels of its time
			// already, so it is not for any other.
			`INSERT INTO deliveries(source, post, destination, state, root)
			SELECT source, post, gone.destination, 'partial', root
			FROM waiting JOIN (SELECT * FROM routes EXCEPT SELECT * FROM fresh) AS gone USING (source)
			WHERE NOT returned ORDER BY place ON CONFLICT DO NOTHING`,
			`INSERT INTO deliveries(source, post, destination, state, root)
			SELECT source, post, fresh.destination, 'done', root
			FROM waiting JOIN fresh USING (source)
			WHERE returned OR (
				(source, fresh.destination) NOT IN (SELECT source, destination FROM routes)
				AND source IN (SELECT source FROM routes JOIN fresh USING (source, destination))
			) ON CONFLICT DO NOTHING`,
			`UPDATE deliveries SET state = 'failed', reported = 0
			WHERE state NOT IN ` + finished + ` AND (source, destination) NOT IN (SELECT source, destination FROM fresh)`,
			keep + orphaned,
			freezeAlbums + orphaned,
			`UPDATE inbox SET payload = NULL WHERE ` + orphaned,
			`DELETE FROM routes`,
			`INSERT INTO routes SELECT source, destination FROM fresh`,
			`DROP TABLE waiting`,
			`DROP TABLE fresh`,
		})
	}))
}
