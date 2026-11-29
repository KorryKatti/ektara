package main

import (
	"strings"
	"testing"

	"charm.land/lipgloss/v2"

	"ektara/asciiart"
)

// artOrigin must point at the cell the sidebar actually left blank.
func TestArtOriginMatchesTheFrame(t *testing.T) {
	for _, width := range []int{60, 100, 160} {
		m := initialModel(nil, nil, "Ektara")
		m.width, m.height = width, 30
		m.track = Track{ID: "origin", Title: "Song"}

		rows := m.sidebarArtRows()
		m.art = "\uE000" + strings.Repeat("\n", rows-1)
		m.artKey = artKey(m.track, m.artWidth())

		col, row, ok := m.artOrigin()
		if !ok {
			t.Fatalf("width %d: no origin for a screen with a sidebar", width)
		}

		lines := strings.Split(m.frame(""), "\n")
		if row >= len(lines) {
			t.Fatalf("width %d: origin row %d is outside the %d line frame", width, row, len(lines))
		}
		at := strings.IndexRune(lines[row], '\uE000')
		if at < 0 {
			t.Fatalf("width %d: the art was not on row %d", width, row)
		}
		if got := lipgloss.Width(lines[row][:at]); got != col {
			t.Errorf("width %d: origin col = %d, art starts at %d", width, col, got)
		}
	}
}

func TestArtOriginWithoutTheMenu(t *testing.T) {
	m := initialModel(nil, nil, "Ektara")
	m.width, m.height = 70, 30
	m.track = Track{ID: "origin", Title: "Song"}

	if m.showSidebar() {
		t.Skip("the test screen is wide enough for the menu")
	}

	rows := m.sidebarArtRows()
	m.art = "\uE000" + strings.Repeat("\n", rows-1)
	m.artKey = artKey(m.track, m.artWidth())

	col, row, ok := m.artOrigin()
	if !ok {
		t.Fatal("no origin on a screen without the menu")
	}

	lines := strings.Split(m.frame(""), "\n")
	at := strings.IndexRune(lines[row], '\uE000')
	if at < 0 {
		t.Fatalf("the art was not on row %d", row)
	}
	if got := lipgloss.Width(lines[row][:at]); got != col {
		t.Errorf("origin col = %d, art starts at %d", col, got)
	}
}

func TestArtImagePlace(t *testing.T) {
	got := artImagePlace(3, 4, 10, 5, []byte("not really a png"))

	if !strings.HasPrefix(got, "\x1b7\x1b[5;4H") {
		t.Errorf("does not save the cursor and move to row 5 col 4: %q", got)
	}
	if !strings.HasSuffix(got, "\x1b8") {
		t.Errorf("does not restore the cursor: %q", got)
	}
	for _, want := range []string{
		"a=T", "f=100", "i=70707", "C=1", "z=1", "c=10", "r=5", "q=2",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q: %q", want, got)
		}
	}
}

func TestArtImagePlaceChunks(t *testing.T) {
	png := make([]byte, 9000)
	for i := range png {
		png[i] = byte(i)
	}

	got := artImagePlace(0, 0, 10, 5, png)

	if n := strings.Count(got, "\x1b_G"); n != 3 {
		t.Fatalf("expected 3 chunks, got %d", n)
	}
	if !strings.Contains(got, "m=1") {
		t.Error("missing continuation flag")
	}
	if !strings.Contains(got, "m=0") {
		t.Error("last chunk is not marked as the end")
	}
}

func TestArtModeOverride(t *testing.T) {
	t.Setenv("EKTARA_ART", "blocky")
	if kittySupported() {
		t.Error("EKTARA_ART=blocky did not force the drawing")
	}

	t.Setenv("EKTARA_ART", "image")
	if !kittySupported() {
		t.Error("EKTARA_ART=image did not force the picture")
	}
}

// The image is centred in the sidebar rather than pinned to its left edge.
func TestTheImageIsCentred(t *testing.T) {
	t.Setenv("EKTARA_ART", "image")

	m := initialModel(nil, nil, "Ektara")
	m.width, m.height = 120, 40
	m.mode = modePlaying
	m.track = Track{ID: "centre", Title: "Song"}

	col, row, ok := m.artImageOrigin()
	if !ok {
		t.Fatal("no image origin")
	}
	artCol, artRow, _ := m.artOrigin()
	if row != artRow {
		t.Errorf("image row = %d, want the art row %d", row, artRow)
	}

	pad := (m.playerWidth() - 2 - m.artWidth()) / 2
	if pad < 1 {
		t.Skipf("the image already fills the sidebar (pad %d)", pad)
	}
	if got := col - artCol; got != pad {
		t.Errorf("image is %d columns in, want %d", got, pad)
	}
}

// The real image is sized from the sidebar rather than a fixed number, and its
// rows follow from that width, so the placement box has the picture's own shape.
func TestTheImageIsSizedFromTheSidebar(t *testing.T) {
	t.Setenv("EKTARA_ART", "image")

	for _, width := range []int{80, 120, 200} {
		m := initialModel(nil, nil, "Ektara")
		m.width, m.height = width, 40
		m.mode = modePlaying
		m.track = Track{ID: "size", Title: "Song"}

		want := artWidthFor(m.sidebarArtRows(), m.playerWidth()+2)
		if got := m.artWidth(); got != want {
			t.Errorf("width %d: art width = %d, want the sidebar's %d", width, got, want)
		}
		if got, want := m.artRows(), asciiart.RowsFor(m.artWidth()); got != want {
			t.Errorf("width %d: art rows = %d, want %d", width, got, want)
		}
	}

	// a wider terminal gets a wider cover
	small := initialModel(nil, nil, "Ektara")
	small.width, small.height = 90, 40
	small.mode = modePlaying
	big := initialModel(nil, nil, "Ektara")
	big.width, big.height = 200, 40
	big.mode = modePlaying
	if small.artWidth() >= big.artWidth() {
		t.Errorf("the cover did not grow with the terminal: %d then %d",
			small.artWidth(), big.artWidth())
	}
}

// With nothing playing the embedded banner is a real image too, not a braille
// drawing, and it leaves exactly its own height of blank text to paint over.
func TestTheBannerUsesTheRealImage(t *testing.T) {
	t.Setenv("EKTARA_ART", "image")

	artCache.Lock()
	artCache.byKey = map[string]string{}
	artCache.img = map[string][]byte{}
	artCache.Unlock()

	m := initialModel(nil, nil, "Ektara")
	m.width, m.height = 120, 40
	m.mode = modePlaying

	if cmd := m.wantArt(); cmd == nil {
		t.Fatal("the banner was not fetched as an image")
	}

	// once it has arrived the text banner makes way for it
	m.artImage = true
	m.artKey = artKey(m.track, m.artWidth())

	got := m.sidebarArt()
	if strings.Trim(got, "\n") != "" {
		t.Errorf("the banner is still drawn as text: %q", got)
	}
	if n := strings.Count(got, "\n") + 1; n != m.artRows() {
		t.Errorf("the banner left %d rows blank, want %d", n, m.artRows())
	}
}
