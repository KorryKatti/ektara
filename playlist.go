package main

import (
	"database/sql"
	"strings"
	"time"
)

type Playlist struct {
	ID int
	Name string
	Description string
	CreatedAt time.Time
	// will add more later , these should be fine for now
}

func createPlaylist(db *sql.DB,name,description string)(int64,error){
	res,err:=db.Exec(`INSERT INTO playlists (name,description) VALUES(?, ?)`,name,description)
	if err!=nil{
		return 0,err
	}
	return res.LastInsertId()
}

func listPlaylists(db *sql.DB) ([]Playlist, error) {
	rows, err := db.Query(`SELECT id, name, description, created_at FROM playlists ORDER BY id DESC`)
	if err != nil {
		return []Playlist{}, err
	}
	defer rows.Close()

	var out []Playlist
	for rows.Next() {
		var p Playlist
		if err := rows.Scan(&p.ID, &p.Name, &p.Description, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func playlistTracks(db *sql.DB, playlistID int64) ([]Track, error) {
	rows, err := db.Query(`
		SELECT yt_id, title, filename, page_url, stream,
		       artist, album, song, genres, duration_ms
		FROM playlist_tracks
		WHERE playlist_id = ?
		ORDER BY position ASC
	`, playlistID)
	if err != nil {
		return []Track{}, err
	}
	defer rows.Close()

	var out []Track
	for rows.Next() {
		var (
			t          Track
			streamInt  int64
			genres     string
			durationMS int64
		)
		if err := rows.Scan(
			&t.ID, &t.Title, &t.Filename, &t.PageURL, &streamInt,
			&t.Artist, &t.Album, &t.Song, &genres, &durationMS,
		); err != nil {
			return nil, err
		}

		t.Stream = streamInt != 0
		if genres != "" {
			t.Genres = strings.Split(genres, ",")
		}
		t.Duration = time.Duration(durationMS) * time.Millisecond

		out = append(out, t)
	}
	return out, rows.Err()
}

func addTrackToPlaylist(db *sql.DB, playlistID int64, position int, t Track) error {
	_, err := db.Exec(`
		INSERT INTO playlist_tracks (
			playlist_id, position,
			yt_id, title, filename, page_url, stream,
			artist, album, song, genres, duration_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		playlistID, position,
		t.ID, t.Title, t.Filename, t.PageURL, t.Stream,
		t.Artist, t.Album, t.Song, t.genreString(), t.Duration.Milliseconds(),
	)
	return err
}

func appendTrackToPlaylist(db *sql.DB, playlistID int64, t Track) error {
	var pos sql.NullInt64
	err := db.QueryRow(
		`SELECT MAX(position) FROM playlist_tracks WHERE playlist_id = ?`,
		playlistID,
	).Scan(&pos)
	if err != nil {
		return err
	}

	next := 0
	if pos.Valid {
		next = int(pos.Int64) + 1
	}
	return addTrackToPlaylist(db, playlistID, next, t)
}

func renamePlaylist(db *sql.DB, id int64, name string) error {
	_, err := db.Exec(`UPDATE playlists SET name = ? WHERE id = ?`, name, id)
	return err
}

func deletePlaylist(db *sql.DB, id int64) error {
	_, err := db.Exec(`DELETE FROM playlists WHERE id = ?`, id)
	return err
}

func removeTrackFromPlaylist(db *sql.DB, playlistID int64, position int) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(
		`DELETE FROM playlist_tracks WHERE playlist_id = ? AND position = ?`,
		playlistID, position,
	); err != nil {
		return err
	}

	if _, err := tx.Exec(`
		UPDATE playlist_tracks
		SET position = position - 1
		WHERE playlist_id = ? AND position > ?
	`, playlistID, position); err != nil {
		return err
	}

	return tx.Commit()
}



func initPlaylists(db *sql.DB) error {
	_,err:=db.Exec(`
		CREATE TABLE IF NOT EXISTS playlists(
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL,
			description TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			cover_image TEXT,
			position_vert INTEGER,
			position_hor INTEGER,
			open_count INTEGER DEFAULT 0
		)
	`)
	if err!=nil{
		return err
	}
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS playlist_tracks (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			playlist_id INTEGER NOT NULL,
			position    INTEGER NOT NULL,

			yt_id       TEXT,
			title       TEXT NOT NULL,
			filename    TEXT,
			page_url    TEXT,
			stream      INTEGER NOT NULL DEFAULT 0,

			artist      TEXT,
			album       TEXT,
			song        TEXT,
			genres      TEXT,
			duration_ms INTEGER,

			added_at    DATETIME DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (playlist_id) REFERENCES playlists(id) ON DELETE CASCADE
		)
	`)
	if err != nil {
		return err
	}

	_, err = db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_playlist_tracks_order
		ON playlist_tracks(playlist_id, position)
	`)
	return err
}