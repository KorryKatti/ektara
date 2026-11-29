package main

// Cover art: fetch a track's thumbnail and hand it to the terminal, as a real
// image where that is possible and as a braille drawing everywhere else.

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"log"
	"strconv"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"ektara/asciiart"
)

const (
	artTimeout = 5 * time.Second

	// A resize clears the screen, image included, so the paint waits a frame.
	artPlaceDelay = 60 * time.Millisecond
)

type artMsg struct {
	key string
	art string
	img []byte
}

type artPlaceMsg struct{}

var artCache = struct {
	sync.Mutex
	byKey map[string]string
	img   map[string][]byte
}{byKey: map[string]string{}, img: map[string][]byte{}}

func artKey(t Track, width int) string {
	return t.ID + "/" + strconv.Itoa(width)
}

func cachedArt(key string) string {
	artCache.Lock()
	defer artCache.Unlock()
	return artCache.byKey[key]
}

func cachedImage(key string) []byte {
	artCache.Lock()
	defer artCache.Unlock()
	return artCache.img[key]
}

func artCmd(t Track, cols, rows int) tea.Cmd {
	if cols < 8 || rows < 1 {
		return nil
	}

	picture := kittySupported()
	banner := t.Title == ""

	// The banner is drawn from the embedded jpeg by coverArt, so only the real
	// image path has anything to fetch for it.
	if banner && !picture {
		return nil
	}

	key := artKey(t, cols)

	if picture {
		if cachedImage(key) != nil {
			return nil
		}
	} else if cachedArt(key) != "" {
		return nil
	}

	if !banner && thumbnailURL(t.ID) == "" {
		return nil // a local mp3 has no thumbnail
	}

	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), artTimeout)
		defer cancel()

		img, err := loadCover(ctx, t, picture)
		if err != nil {
			log.Printf("cover: %v", err)
			return nil
		}

		if picture {
			var buf bytes.Buffer
			if err := png.Encode(&buf, asciiart.Trim(img)); err != nil {
				log.Printf("cover: %v", err)
				return nil
			}
			png := buf.Bytes()

			artCache.Lock()
			artCache.img[key] = png
			artCache.Unlock()

			return artMsg{key: key, img: png}
		}

		art, err := asciiart.Render(img, asciiart.Options{
			Width:      cols,
			Color:      true,
			Mode:       asciiart.Braille,
			Trim:       true,
			Background: contentPanel,
		})
		if err != nil {
			log.Printf("cover: %v", err)
			return nil
		}

		artCache.Lock()
		artCache.byKey[key] = art
		artCache.Unlock()

		return artMsg{key: key, art: art}
	}
}

// loadCover fetches a track's thumbnail, or decodes the embedded banner when no
// track is playing. A real image tries the sharper addresses first.
func loadCover(ctx context.Context, t Track, picture bool) (image.Image, error) {
	if t.Title == "" {
		img, _, err := image.Decode(bytes.NewReader(coverJPG))
		return img, err
	}

	if t.ID == "" {
		return nil, fmt.Errorf("no thumbnail for %q", t.Filename)
	}

	urls := []string{thumbnailURL(t.ID)}
	if picture {
		urls = thumbnailURLs(t.ID)
	}

	var err error
	for _, url := range urls {
		var img image.Image
		if img, err = asciiart.FetchURL(ctx, url); err == nil {
			return img, nil
		}
	}
	return nil, err
}

func (m model) onArt(msg artMsg) (tea.Model, tea.Cmd) {
	want := artKey(m.track, m.artWidth())
	if msg.key != want {
		return m, nil
	}

	if msg.img != nil {
		m.art = ""
		m.artKey = want
		m.artImage = true
		return m, artPlaceTick()
	}

	m.art = msg.art
	m.artKey = want
	if m.artImage {
		m.artImage = false
		return m, tea.Raw(artImageClear())
	}
	return m, nil
}

func (m model) onArtPlace() (tea.Model, tea.Cmd) {
	if m.width == 0 || !m.showPlayer() {
		return m, nil
	}

	key := artKey(m.track, m.artWidth())
	png := cachedImage(key)
	if png == nil {
		return m, nil
	}

	col, row, ok := m.artImageOrigin()
	if !ok {
		return m, nil
	}

	m.art = ""
	m.artKey = key
	m.artImage = true

	return m, tea.Raw(artImageClear() + artImagePlace(col, row, m.artWidth(), m.artRows(), png))
}

func artPlaceTick() tea.Cmd {
	return tea.Tick(artPlaceDelay, func(time.Time) tea.Msg {
		return artPlaceMsg{}
	})
}
