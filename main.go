package main

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"database/sql"
	"ektara/asciiart"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	_ "image/jpeg" // so image.Decode can read the cover, which is a jpeg
	"image/png"
	_ "image/png"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/gen2brain/go-mpv"
	"github.com/hugolgst/rich-go/client"
	"github.com/hugolgst/rich-go/ipc"
	"github.com/lrstanley/go-ytdlp"
	_ "github.com/mattn/go-sqlite3"
)

// ==================== main.go ====================

// Entry point: set up the log, open the library, create the one player, hand the
// model to Bubble Tea. The interface is in model.go, keys.go, queue.go, cmds.go
// and draw.go.
// What this binary thinks it is. build.sh stamps both in from git with
// -ldflags, so a tag is the only thing that changes them; a plain go build
// leaves the defaults, which are still readable rather than blank.
var (
	version = "dev"
	commit  = "unknown"
)

const discordAppID = "1553038133006704670"

// Fast enough for a smooth progress bar, slow enough to cost nothing.
const redrawEvery = 100 * time.Millisecond

// The one line --version prints. Everything a bug report needs to match a
// binary to a build: the name, the git version, the commit, and the Go and
// platform it was built with.
func versionLine() string {
	return fmt.Sprintf("ektara %s (commit %s, %s, %s/%s)",
		version, commit, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}

func main() {
	larp := flag.String("larp", "Ektara", "override the app header name")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	// --version answers and leaves, before the log file and the database are
	// touched: neither is needed to say what this is.
	if *showVersion {
		fmt.Println(versionLine())
		return
	}

	appName := *larp
	if appName == "" {
		appName = "Ektara"
	}

	// Nothing may write a log line to the terminal: the interface owns it, and a
	// line lands in the middle of the drawing. A missing log is a nuisance, a
	// garbled screen is a bug, so it is thrown away instead.
	if path, err := logPath(); err == nil {
		if lf, err := tea.LogToFile(path, ""); err == nil {
			defer lf.Close()
		} else {
			log.SetOutput(io.Discard)
		}
	} else {
		log.SetOutput(io.Discard)
	}

	db, err := openDB()
	if err != nil {
		fmt.Println("Could not open songs.db:", err)
		os.Exit(1)
	}
	defer db.Close()

	// Created before the interface starts: it opens the audio device, which is
	// slow and pointless if we never play anything.
	audio, err := newPlayer()
	if err != nil {
		fmt.Println("Could not open the audio player:", err)
		os.Exit(1)
	}
	defer audio.Close()

	// Discord is optional and nothing connects here. The model owns it, because a
	// connection has to be retried for the whole run rather than attempted once.
	p := tea.NewProgram(initialModel(db, audio, appName))
	if _, err := p.Run(); err != nil {
		fmt.Println("Alas, there's been an error:", err)
		os.Exit(1)
	}
}

// ==================== model.go ====================

// The model: what the interface remembers, and the three methods Bubble Tea
// drives. Update takes a message and hands back a changed model plus a command
// to run later; View turns the model into text.
// Which screen is on the terminal. Only one at a time.
type mode int

const (
	modeMenu           mode = iota // the list of things you can do
	modeHome                       // the home screen
	modeSearch                     // typing a name for YouTube, or typing a number
	modeResults                    // picking one of the search results
	modeFiles                      // picking an mp3 in the library folder
	modeHistory                    // picking something from the history
	modePlaying                    // the player
	modeLyrics                     // words of the track playing
	modePlaylists                  // list of playlists
	modePlaylistTracks             // tracks inside one playlist
)

// The choices down the left, in the order they are shown. The iota constants
// below count these in the same order, so adding one means adding a constant too.
var menuItems = []string{
	"Home",
	"Download",
	"Offline",
	"History",
	"Stream",
	"Queue",
	"Playlists",
	"Quit",
}

// One line each, same order as menuItems, shown for whatever the cursor is on.
var menuDescriptions = []string{
	"the home screen",
	"search YouTube and save it to disk",
	"play an mp3 already in your library",
	"play something played before",
	"play from YouTube without saving it",
	"play several tracks one after another",
	"pretty obvious bro",
	"leave",
}

// genres for a track or news that mb couldnt be reached
type genresMsg struct {
	// prevent late answer from landing on wrong track
	forTrack string
	genres   []string
	err      error
}

// The line for whichever row the cursor is on.
func (m model) menuDescription() string {
	if m.menuCursor < 0 || m.menuCursor >= len(menuDescriptions) {
		return ""
	}
	return menuDescriptions[m.menuCursor]
}

// Named so the code can say menuSearch instead of 3.
const (
	menuHome     = iota // 0
	menuOnline          // 1
	menuOffline         // 2
	menuHistory         // 3
	menuStream          // 4
	menuQueue           // 5
	menuPlaylist        // 6
	menuQuit            // 7
)

// Says "look at the audio again and redraw".
type tickMsg time.Time

// A track finished starting up, one way or the other, with whatever we learned
// about the music on the way.
type trackOpenedMsg struct {
	err   error
	track Track
}

type searchedMsg struct {
	videos []video
	err    error
}

type downloadedMsg struct {
	track Track
	err   error

	// True if the download is queued instead of played

	forQueue bool
}

// An empty list with no error means there is nothing to show, which is different
// from not having looked yet.
type recentMsg struct {
	tracks []Track
}

type playlistsMsg struct {
	playlists []Playlist
	err       error
}

type playlistTracksMsg struct {
	playlistID int64
	tracks     []Track
	err        error
}

// the words for a track , or the news that lrclib could not be reached
type lyricsMsg struct {
	// Prevents late lyrics from appearing on the wrong track
	forTrack string
	lyrics   lyrics
	err      error
}

// Everything the program remembers.
type model struct {
	db   *sql.DB
	opts options

	mode mode

	// How big the terminal is. 0 means it has not said yet.
	width  int
	height int

	// --- menu screen ---
	menuCursor int

	// --- search screen ---
	// The box the user is typing into: a search name or a number.
	searchInput string
	// The optional artist, and which of the two boxes has the focus.
	searchArtist string
	searchFocus  int
	// True when this screen wants a number rather than a name.
	askingCount bool
	// Remembers whether we came from "Online" or "Stream".
	searchWasStream bool
	// True from the moment enter is pressed until the results land.
	searching bool

	// --- the three list screens (results, files, history) ---
	// All three are the same shape, so they share one set of fields.
	items      []item
	itemCursor int

	// The history, most recent first. Kept on the model rather than read while
	// drawing, because a query there would freeze the program. A snapshot: nothing
	// updates it while ektara runs.
	recent []Track

	// --- the queue being built ---
	// How many tracks are still to be picked. 0 means the next pick plays straight
	// away.
	queueWanted int
	queue       []Track

	// --- the player ---
	index int
	track Track
	// A pointer because there is one mpv instance for the whole session.
	player  audio
	loading bool

	// The truth about the player; the mpv instance is told what they say, never
	// the other way round.
	paused bool
	muted  bool
	volume float64

	// Copied out of the audio on every tick. Nothing else sets them.
	elapsed time.Duration
	length  time.Duration

	// A short lived message, for "shuffle on" and "volume 60%".
	notice      string
	noticeUntil time.Time

	// The most recent playback failure, kept until something replaces it. Unlike
	// notice it does not expire, because a broken track is skipped straight away.
	lastError string

	// Counts ticks, only to move the animation shown while a background job runs.
	spin int

	// When playback began. Discord is given the same time, which is what makes
	// its elapsed clock survive a pause.
	startTime time.Time

	// Worked out once and then never touched, so it does not flicker on every
	// frame.
	greeting string

	// The cover for the current track, already drawn as text, with the track and
	// width it was drawn for. The drawing arrives late, so the key says what it is
	// actually of and a late answer is dropped rather than shown against the wrong
	// song.
	art    string
	artKey string
	// set when the terminal is showing the real picture rather than a drawing
	artImage bool

	// Tracks which song the lyrics belong to and whether lookup failed
	lyrics    lyrics
	lyricsFor string
	// Remembers the previous screen so closing lyrics returns there
	lyricsFrom    mode
	lyricsLoading bool
	lyricsFailed  bool
	// Where the words are scrolled to, and whether the user put them there.
	// Following the music is the default; scrolling once turns it off until the
	// next track, so the text does not fight the reading.
	lyricsTop    int
	lyricsPinned bool
	// How late (+) or early (-) the words run, in this track's session.
	lyricOffset time.Duration

	// A pointer because there is one for the session, and it carries its own lock.
	presence *presence

	// Whether the queue was already shuffled, so turning shuffle on part way
	// through shuffles only what is left.
	wasShuffled bool

	// true from the moment a queue starts until it runs out or program tstops
	// basically doing independence , letting music continue while the whole app is browseable.
	rolling bool

	// Name shown in the app header.
	appName string

	// the playlists
	playlists          []Playlist
	selectedPlaylistID int64
}

// One row in a list screen.
type item struct {
	title string
	track Track
	// True for a search result that has to be saved before it can play: picking
	// one starts a download rather than playing.
	needsDownload bool
}

func initialModel(db *sql.DB, a audio, appName string) model {
	return model{
		db:         db,
		mode:       modeHome,
		menuCursor: menuHome,
		opts:       options{},
		player:     a,
		appName:    appName,
		// 1.0 is full volume.
		volume: 1.0,
		// Made here rather than passed in, so there is no way to build a model
		// with no presence to ask.
		presence: newPresence(discordAppID),
		greeting: timeMsg(),
	}
}

// Called once at the start. Starting the tick here is what gets the clock
// running.
func (m model) Init() tea.Cmd {
	// The status goes up as a command rather than written here, because it is a
	// socket write and this is the goroutine that draws. The history is read in
	// the background too, so the first screen has something real on it.
	var cmds []tea.Cmd
	if m.db != nil {
		cmds = append(cmds, recentCmd(m.db))
	}

	return tea.Batch(append(cmds, tick(), m.presence.hideCmd())...)
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.art = ""
		m.artKey = ""
		m.artImage = false
		return m, tea.Batch(m.wantArt(), artPlaceTick())

	case tickMsg:
		// Presence gets its turn here rather than inside onTick, which returns
		// early in several places.
		next, cmd := m.onTick()
		// A model built by hand has no presence, and the clock runs whether or not
		// anything is playing.
		if m.presence != nil {
			if retry := m.presence.retryCmd(); retry != nil {
				cmd = tea.Batch(cmd, retry)
			}
		}
		return next, cmd

	case trackOpenedMsg:
		return m.onTrackOpened(msg)

	case searchedMsg:
		return m.onSearched(msg)

	case downloadedMsg:
		return m.onDownloaded(msg)

	case recentMsg:
		m.recent = msg.tracks
		return m, nil

	case artMsg:
		return m.onArt(msg)

	case artPlaceMsg:
		return m.onArtPlace()

	case lyricsMsg:
		return m.onLyrics(msg)

	case genresMsg:
		return m.onGenres(msg)

	case playlistsMsg:
		if msg.err != nil {
			m.say("Could not load playlists: " + msg.err.Error())
			return m, nil
		}
		m.playlists = msg.playlists
		m.mode = modePlaylists
		m.itemCursor = 0
		// something to display playlist here
		return m, nil

	case playlistTracksMsg:
		if msg.playlistID != m.selectedPlaylistID {
			return m, nil // stale response
		}
		if msg.err != nil {
			m.say("Could not load playlist: " + msg.err.Error())
			return m, nil
		}
		m.items = tracksToItems(msg.tracks)
		m.itemCursor = 0
		m.mode = modePlaylistTracks
		return m, nil

	case tea.KeyPressMsg:
		return m.onKey(msg)
	}

	return m, nil
}

// The drawing goes to the alternate screen, so every frame starts from a blank
// one. Without it, a long list leaves its lower rows behind when esc switches to
// a shorter box.
func (m model) View() tea.View {
	var s string

	switch m.mode {
	case modeMenu:
		s = m.drawMenu()
	case modeHome:
		s = m.drawHome()
	case modeSearch:
		s = m.drawSearch()
	case modeResults, modeFiles, modeHistory:
		s = m.drawItems()
	case modePlaying:
		s = m.drawPlayer()
	case modeLyrics:
		s = m.drawLyrics()
	}

	v := tea.NewView(s)
	v.AltScreen = true
	return v
}

// ==================== keys.go ====================

// The keys: every key press, and which screen it belongs to. A handler changes
// the model and returns the command that should follow from it.
// The front door for keys: ctrl+c for every screen, then the rest to whichever
// screen is showing.
func (m model) onKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// ctrl+c always quits, so no screen can trap the user.
	if msg.String() == "ctrl+c" {
		return m.quit()
	}

	// Music keys work on every screen, except the search box where keys are used for typing
	if m.mode != modeSearch {
		if next, cmd, handled := m.transportKey(msg); handled {
			return next, cmd
		}
	}

	switch m.mode {
	case modeMenu:
		return m.onMenuKey(msg)
	case modeHome:
		return m.onHomeKey(msg)
	case modeSearch:
		return m.onSearchKey(msg)
	case modeResults, modeFiles, modeHistory:
		return m.onListKey(msg)
	case modePlaying:
		return m.onPlayerKey(msg)
	case modeLyrics:
		return m.onLyricsKey(msg)
	}

	return m, nil
}

func (m model) onMenuKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "q":
		return m.quit()

	case "up", "k":
		if m.menuCursor > 0 {
			m.menuCursor--
		}

	case "down", "j":
		if m.menuCursor < len(menuItems)-1 {
			m.menuCursor++
		}

	// Typing the number jumps straight to that row.
	case "1", "2", "3", "4", "5", "6", "7", "8", "9":
		n := int(msg.String()[0] - '1')
		if n < len(menuItems) {
			m.menuCursor = n
			return m.startMenuChoice()
		}

	case "enter":
		return m.startMenuChoice()
	}

	return m, nil
}

func (m model) startMenuChoice() (tea.Model, tea.Cmd) {
	switch m.menuCursor {

	case menuHome:
		m.mode = modeHome
		return m, nil

	case menuQuit:
		return m.quit()

	// "Online" and "Stream" both start by asking for a name to look up.
	case menuOnline, menuStream:
		m.mode = modeSearch
		m.searchInput = ""
		m.searchArtist = ""
		m.searchFocus = 0
		m.askingCount = false
		m.searchWasStream = m.menuCursor == menuStream
		return m, nil

	// "Queue" uses the same typing screen, but for a number.
	case menuQueue:
		m.mode = modeSearch
		m.searchInput = ""
		m.searchArtist = ""
		m.searchFocus = 0
		m.askingCount = true
		return m, nil

	case menuOffline:
		tracks, err := localFiles()
		if err != nil {
			m.say("Could not list your library: " + err.Error())
			return m, nil
		}
		if len(tracks) == 0 {
			m.say("No mp3 files in your library.")
			return m, nil
		}
		m.mode = modeFiles
		m.items = tracksToItems(tracks)
		m.itemCursor = 0
		return m, nil

	case menuHistory:
		tracks, err := historyTracks(m.db)
		if err != nil {
			m.say("Could not read the history: " + err.Error())
			return m, nil
		}
		if len(tracks) == 0 {
			m.say("Nothing has been played yet.")
			return m, nil
		}
		m.mode = modeHistory
		m.items = tracksToItems(tracks)
		m.itemCursor = 0
		return m, nil

	case menuPlaylist:
		return m, loadPlaylistsCmd(m.db)
	}

	return m, nil
}

func (m model) onSearchKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		// Leaving while a search is out cancels its result, so a late answer cannot
		// yank the user back to a screen they walked away from.
		m.searching = false
		m.mode = modeMenu
		return m, nil

	case "tab":
		if !m.askingCount && !m.searching {
			m.searchFocus = 1 - m.searchFocus
		}
		return m, nil

	case "enter":
		// One search at a time: a second enter would start a duplicate request.
		if m.searching {
			return m, nil
		}
		if m.askingCount {
			return m.startQueue()
		}
		if strings.TrimSpace(m.searchInput) == "" {
			return m, nil
		}
		// Searching takes a network round trip, so it happens in the background.
		m.searching = true
		return m, searchCmd(m.db, m.youtubeQuery())

	case "backspace":
		if m.askingCount || m.searchFocus == 0 {
			if m.searchInput != "" {
				m.searchInput = m.searchInput[:len(m.searchInput)-1]
			}
		} else if m.searchArtist != "" {
			m.searchArtist = m.searchArtist[:len(m.searchArtist)-1]
		}
		return m, nil
	}

	// Anything else that is a plain character gets typed into the focused box.
	if !m.searching && len(msg.Key().Text) > 0 {
		if m.askingCount || m.searchFocus == 0 {
			m.searchInput += msg.Key().Text
		} else {
			m.searchArtist += msg.Key().Text
		}
	}
	return m, nil
}

// The term sent to YouTube, with the artist in front unless the term has it.
func (m model) youtubeQuery() string {
	song := strings.TrimSpace(m.searchInput)
	artist := strings.TrimSpace(m.searchArtist)
	if artist == "" || strings.Contains(strings.ToLower(song), strings.ToLower(artist)) {
		return song
	}
	return artist + " " + song
}

// Collects the requested number of tracks; a single track plays normally
func (m model) startQueue() (tea.Model, tea.Cmd) {
	n := 0
	if _, err := fmt.Sscanf(strings.TrimSpace(m.searchInput), "%d", &n); err != nil || n < 1 {
		m.mode = modeMenu
		m.say("That is not a number of tracks.")
		return m, nil
	}

	if n == 1 {
		m.queueWanted = 0
		m.mode = modeMenu
		return m, nil
	}

	m.queueWanted = n
	// Appends tracks to the current queue if playing; otherwise starts a new queue
	if !m.rolling {
		m.queue = nil
	}
	m.mode = modeMenu
	m.menuCursor = 0
	return m, nil
}

func (m model) onListKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "q":
		m.mode = modeMenu
		m.askingCount = false
		return m, nil

	case "up", "k":
		if m.itemCursor > 0 {
			m.itemCursor--
		}

	case "down", "j":
		if m.itemCursor < len(m.items)-1 {
			m.itemCursor++
		}

	// Enter plays the selected track; e queues it for quick access
	case "enter", "e":
		if m.itemCursor >= len(m.items) {
			return m, nil
		}
		picked := m.items[m.itemCursor]
		adding := msg.String() == "e"

		// Downloads the selected result and plays it when ready
		if picked.needsDownload {
			m.say("Downloading ...")
			return m, downloadCmd(picked.track.ID, picked.track.Title, picked.track.ArtistHint, adding)
		}

		// Adds the track to the queue and plays when all requested tracks are collected
		if m.queueWanted > 0 {
			m.queue = append(m.queue, picked.track)
			m.queueWanted--
			if m.queueWanted == 0 {
				// Appends the new queue to the current one without interrupting playback
				if m.rolling {
					m.say("added to the queue")
					m.mode = modeMenu
					return m, nil
				}
				return m.playQueue(m.queue)
			}
			m.mode = modeMenu
			return m, nil
			// doc strings are amazing i should ask ai to add it to all the things
		}
		if adding {
			return m.enqueue(picked.track)
		}
		return m.playQueue([]Track{picked.track})
	}

	return m, nil
}

// Handle music keys on any screen, pass other keys through, and ignore music keys until a track is loaded
func (m model) transportKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {

	// Keeps lyrics visible while the audio is loading
	if msg.String() == "l" {
		next, cmd := m.toggleLyrics()
		return next, cmd, true
	}

	// On the words screen the arrows move the text instead of the music. There
	// is nothing to lose: the position stays on the player bar either way.
	if m.mode == modeLyrics {
		if step := lyricScrollStep(msg.String()); step != 0 {
			next, cmd := m.scrollLyrics(step)
			return next, cmd, true
		}
		if len(m.lyrics.Synced) > 0 {
			switch msg.String() {
			case "+", "=":
				m.shiftLyrics(lyricOffsetStep)
				return m, nil, true
			case "-", "_":
				m.shiftLyrics(-lyricOffsetStep)
				return m, nil, true
			case "r":
				m.lyricOffset = 0
				m.say("lyrics timing reset")
				return m, nil, true
			}
		}
	}

	if m.loading {
		return m, nil, false
	}
	switch msg.String() {
	case "p":
		if m.paused {
			m.paused = false
			if m.player != nil {
				m.player.Play()
			}
			return m, m.presence.showCmd(m.track, m.startTime), true
		}
		m.paused = true
		if m.player != nil {
			m.player.Pause()
		}
		return m, m.presence.hideCmd(), true
		// The arrow keys seek through the track. h and l used to do it as well,
		// but l is the lyrics key now, and half a pair is worse than none.
	case "left":
		next, cmd := m.seek(-5 * time.Second)
		return next, cmd, true

	case "right":
		next, cmd := m.seek(5 * time.Second)
		return next, cmd, true

	case "a":
		// Don't wrap around; the first track has no previous track
		if m.index > 0 {
			next, cmd := m.move(-1)
			return next, cmd, true
		}
		return m, nil, true

	case "d":
		next, cmd := m.move(1)
		return next, cmd, true

	case "s":
		m.say(m.opts.toggle("shuffle", &m.opts.shuffle))
		return m, nil, true

	case "r":
		m.say(m.opts.toggle("repeat", &m.opts.repeat))
		return m, nil, true

	case "m":
		if m.muted {
			m.muted = false
		} else {
			m.muted = true
		}
		if m.player != nil {
			m.player.SetVolume(m.soundVolume())
		}
		if m.muted {
			m.say("muted")
		} else {
			m.say("unmuted")
		}
		return m, nil, true

		// Support = and + because keyboard layouts handle Shift+= differently
	case "+", "=":
		m.volume = clampVolume(m.volume + 0.05)
		if m.player != nil {
			m.player.SetVolume(m.soundVolume())
		}
		m.say(fmt.Sprintf("volume %d%%", int(m.volume*100+0.5)))
		return m, nil, true
	case "-", "_":
		m.volume = clampVolume(m.volume - 0.05)
		if m.player != nil {
			m.player.SetVolume(m.soundVolume())
		}
		m.say(fmt.Sprintf("volume %d%%", int(m.volume*100+0.5)))
		return m, nil, true
	}
	return m, nil, false
}

// Toggles lyrics and returns to the previous screen when closed
func (m model) toggleLyrics() (tea.Model, tea.Cmd) {
	if m.mode == modeLyrics {
		m.mode = m.lyricsFrom
		return m, nil
	}
	if m.track.Title == "" {
		m.say("nothing playing")
		// you couldn't tell her that you lost them
		return m, nil
	}
	m.lyricsFrom = m.mode
	m.mode = modeLyrics
	return m, nil
}

// Handles leaving the lyrics screen; transport keys are handled earlier
const lyricOffsetStep = 100 * time.Millisecond

// Moves the words later (+) or earlier (-), up to five seconds either way.
func (m *model) shiftLyrics(by time.Duration) {
	m.lyricOffset = max(-5*time.Second, min(m.lyricOffset+by, 5*time.Second))
	m.say(fmt.Sprintf("lyrics %+.1fs", m.lyricOffset.Seconds()))
}

// How far an arrow moves the words. Zero means it is not a scrolling key.
func lyricScrollStep(key string) int {
	switch key {
	case "up":
		return -1
	case "down":
		return 1
	case "left":
		return -5
	case "right":
		return 5
	}
	return 0
}

// Scrolls the words instead of seeking, which is what the arrows do everywhere
// else. The first press starts from wherever following the music had the block,
// so it does not jump, and from then on it stays where it is put.
func (m model) scrollLyrics(delta int) (tea.Model, tea.Cmd) {
	if !m.lyricsPinned {
		m.lyricsTop = m.followStart()
		m.lyricsPinned = true
	}
	m.lyricsTop = max(0, min(m.lyricsTop+delta, m.lyricsTopLimit()))
	return m, nil
}

func (m model) onHomeKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "q":
		m.mode = modeMenu
		return m, nil
	}
	return m, nil
}

func (m model) onLyricsKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "q":
		return m.toggleLyrics()
	}
	return m, nil
}

func (m model) onPlayerKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "q":
		return m.leavePlayer()
	}

	// everythig else here is the music , handlede exacactly as it is everywhere else
	next, cmd, _ := m.transportKey(msg)
	return next, cmd
}

// What to hand the player: zero while muted, otherwise the volume.
func (m model) soundVolume() float64 {
	if m.muted {
		return 0
	}
	return m.volume
}

// cause you're scared and you are not talking
func clampVolume(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// ==================== cmds.go ====================

// Commands: work too slow to do on the goroutine that draws. Each runs in the
// background and hands back a message.
// Waits a moment, then says "look at the audio again".
func tick() tea.Cmd {
	return tea.Tick(redrawEvery, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

// Fetches track genres in the background, using cached results when available and retrying failures on the next play
func genreCmd(db *sql.DB, t Track) tea.Cmd {
	return func() tea.Msg {
		msg := genresMsg{forTrack: lyricsKey(t)}
		genres, err := findGenres(context.TODO(), db, t)
		if err != nil {
			msg.err = err
			return msg
		}
		msg.genres = genres
		return msg
	}
}

// Opens a track. A stream asks yt-dlp to resolve a media url first, so it takes
// seconds and happens off the display's goroutine.
//
// The track comes back with whatever was learned about it on the way.
func openTrackCmd(a audio, t Track) tea.Cmd {
	return func() tea.Msg {
		track, err := openTrack(a, t)
		return trackOpenedMsg{err: err, track: track}
	}
}

func searchCmd(db *sql.DB, query string) tea.Cmd {
	return func() tea.Msg {
		videos, err := searchYouTube(db, query)
		return searchedMsg{videos: videos, err: err}
	}
}

// Reads the history in the background, so the first screen has something real on
// it rather than made up entries.
func recentCmd(db *sql.DB) tea.Cmd {
	return func() tea.Msg {
		tracks, err := historyTracks(db)
		if err != nil {
			// no history is not a reason to refuse to start
			log.Printf("recent: %v", err)
			return recentMsg{}
		}
		return recentMsg{tracks: tracks}
	}
}

func loadPlaylistsCmd(db *sql.DB) tea.Cmd {
	return func() tea.Msg {
		playylist, err := listPlaylists(db)
		if err != nil {
			log.Printf("error in playlist thing: %v", err)
			return playlistsMsg{err: err}
		}
		return playlistsMsg{playlists: playylist}
	}
}

func loadPlaylistTracksCmd(db *sql.DB, playlistID int64) tea.Cmd {
	return func() tea.Msg {
		trracks, err := playlistTracks(db, playlistID)
		if err != nil {
			log.Printf("error in playlist track showing %v", err)
			return playlistTracksMsg{playlistID: playlistID, err: err}
		}
		return playlistTracksMsg{playlistID: playlistID, tracks: trracks}
	}
}

// Downloads a YouTube video as MP3 and returns the track
// forQueue indicates whether to queue or play the track

func downloadCmd(id, title, artistHint string, forQueue bool) tea.Cmd {
	return func() tea.Msg {
		track, err := downloadVideo(id, title)
		track.ArtistHint = artistHint
		return downloadedMsg{track: track, err: err, forQueue: forQueue}
	}
}

// Fetches lyrics with retries, caches found results (including no lyrics), and retries failures later
func lyricsCmd(db *sql.DB, t Track) tea.Cmd {
	return func() tea.Msg {
		msg := lyricsMsg{forTrack: lyricsKey(t)}
		if db != nil {
			if remembered, ok := cachedLyrics(db, t.ID); ok {
				msg.lyrics = remembered
				return msg
			}
		}
		var lastErr error
		for attempt := 0; attempt < 3; attempt++ {
			time.Sleep(time.Duration(attempt) * time.Second)

			found, ok, err := findLyrics(context.TODO(), lyricQueryFromTrack(t))
			if err != nil {
				lastErr = err
				continue
			}
			if ok {
				msg.lyrics = found.asLyrics()
			}
			// Cache valid responses even when no lyrics are found
			if db != nil {
				storeLyrics(db, t, msg.lyrics)
			}
			return msg
		}
		msg.err = lastErr
		return msg
	}
}

// ==================== queue.go ====================

// Playback: starting tracks, the queue, the tick that watches them, and the
// messages that come back when something slow finishes.
// Checks if genres are missing before querying MusicBrainz
func needsGenres(t Track) bool {
	return len(t.Genres) == 0
}

// The one place a queue starts playing.
func (m model) playQueue(queue []Track) (tea.Model, tea.Cmd) {
	m.queue = queue
	m.index = 0
	m.queueWanted = 0
	m.mode = modePlaying
	m.rolling = true

	// Shuffle happens once, here, rather than on every track.
	m.wasShuffled = m.opts.shuffle
	if m.opts.shuffle {
		shuffleQueue(m.queue)
	}

	return m, m.startTrack()
}

// Adds a track to the queue without interrupting playback; plays it immediately if nothing is playing

func (m model) enqueue(t Track) (tea.Model, tea.Cmd) {
	if !m.rolling {
		return m.playQueue([]Track{t})
	}
	m.queue = append(m.queue, t)
	m.say("queued: " + t.Title)
	return m, nil
}

// Sets the model up for the current position and goes off to open the audio.
func (m *model) startTrack() tea.Cmd {
	m.stopTrack()

	// wrapped with the queue length, so repeat can go round again
	m.track = m.queue[m.index%len(m.queue)]

	m.startTime = time.Now()
	m.elapsed = 0
	m.length = 0
	m.paused = false
	m.muted = false
	m.loading = true
	m.notice = ""

	hadImage := m.artImage
	m.art = ""
	m.artKey = artKey(m.track, m.artWidth())
	m.artImage = false

	// Discord is told straight away rather than waiting for the audio, because
	// opening a stream takes a second and a presence that lags looks broken.

	// Fetch lyrics in advance and reset them when the track changes
	m.lyrics = lyrics{}
	m.lyricsLoading = true
	m.lyricsFailed = false
	m.lyricsFor = lyricsKey(m.track)
	m.lyricsPinned = false
	m.lyricsTop = 0
	m.lyricOffset = 0

	// onTick already renews this chain, so starting another would double the refresh rate
	cmds := []tea.Cmd{
		openTrackCmd(m.player, m.track),
		m.presence.showCmd(m.track, m.startTime),
		artCmd(m.track, m.artWidth(), m.artRows()),
		lyricsCmd(m.db, m.track),
	}
	if hadImage {
		cmds = append(cmds, tea.Raw(artImageClear()))
	}
	// Genres are only looked up when the track has none. The answer arrives
	// later and is applied by onGenres; playback never waits for it.
	if needsGenres(m.track) {
		cmds = append(cmds, genreCmd(m.db, m.track))
	}
	return tea.Batch(cmds...)
}

// Ends the audio but keeps the player, and the open device, ready for the next
// track.
func (m *model) stopTrack() {
	if m.player != nil {
		m.player.Stop()
	}
}

// Apply lyrics only if the track hasn't changed
func (m model) onLyrics(msg lyricsMsg) (tea.Model, tea.Cmd) {
	if msg.forTrack != m.lyricsFor {
		return m, nil
	}
	m.lyricsLoading = false
	if msg.err != nil {
		log.Printf("lyrics %s: %v", m.track.label(), msg.err)
		m.lyrics = lyrics{}
		m.lyricsFailed = true
		return m, nil
	}
	m.lyrics = msg.lyrics
	return m, nil
}

// Updates track and queue genres only if the track is still the same
func (m model) onGenres(msg genresMsg) (tea.Model, tea.Cmd) {
	if msg.forTrack != lyricsKey(m.track) {
		return m, nil
	}
	if msg.err != nil {
		// A failed lookup is not "no genres": nothing is cached, so the next
		// play can ask again.
		log.Printf("genres %s: %v", m.track.label(), msg.err)
		return m, nil
	}
	m.track.Genres = msg.genres
	if len(m.queue) > 0 {
		m.queue[m.index%len(m.queue)].Genres = msg.genres
	}
	return m, nil

}

func (m model) move(delta int) (tea.Model, tea.Cmd) {
	// nothing queued
	if len(m.queue) == 0 {
		return m, nil
	}
	m.index += delta

	if m.index >= len(m.queue) {
		if !m.opts.repeat {
			return m.backToMenu()
		}
		m.index = 0
	}

	// Shuffle switched on part way through: shuffle what is left, so the change
	// takes effect now without disturbing the track already going. The index is
	// wrapped, because with repeat on it can be past the end already.
	if m.opts.shuffle && !m.wasShuffled {
		shuffleQueue(m.queue[m.index%len(m.queue):])
	}
	m.wasShuffled = m.opts.shuffle

	return m, m.startTrack()
}

// Leaves the player screen without touching the audio.
func (m model) leavePlayer() (tea.Model, tea.Cmd) {
	m.mode = modeMenu
	return m, nil
}

// earlier used to stop all music , not only for queue ending or music ending
func (m model) backToMenu() (tea.Model, tea.Cmd) {
	m.stopTrack()
	m.mode = modeMenu
	m.queue = nil
	m.queueWanted = 0
	m.loading = false
	m.rolling = false

	// Discord goes to idle once, here, rather than between every pair of tracks.
	return m, m.presence.hideCmd()
}

// The audio is stopped here, right now, and not from inside a command: a command
// runs in a goroutine and would race the program shutting down around it.
func (m model) quit() (tea.Model, tea.Cmd) {
	m.stopTrack()
	return m, tea.Quit
}

func (m model) seek(delta time.Duration) (tea.Model, tea.Cmd) {
	if m.player == nil {
		return m, nil
	}
	m.player.SeekBy(delta)
	// The Discord start time moves with the seek.
	m.startTime = m.startTime.Add(-delta)
	return m, m.presence.showCmd(m.track, m.startTime)
}

// Runs ten times a second: sees whether the track has finished, copies the
// playback position into the model, and sets the next tick going.
//
// Every single path out of here returns tick(): a path returning nil kills the
// clock for good and the progress bar freezes.
func (m model) onTick() (tea.Model, tea.Cmd) {
	m.spin++
	// notices and expiries
	// Check expiry before other guards so notices don't disappear instantly or persist across screens.
	if m.notice != "" && time.Now().After(m.noticeUntil) {
		m.notice = ""
	}
	// Track playback progress , not screen mode , so the progress bar keeps updating when the user leaves the player screen ( rolling )
	if m.rolling && m.player != nil && !m.loading {
		// Use mpv's playback position directly; it already accounts for read-ahead.
		m.elapsed = m.player.Position()
		m.length = m.player.Length()
	}
	// nothing loaded or track still starting , clock on tho
	if !m.rolling || m.loading || m.player == nil {
		return m, tick()
	}
	if !m.player.Playing() && !m.paused {
		// Keep updates running when a song ends, so the display doesn't freeze
		if err := m.player.Err(); err != nil {
			// Only save tracks that finish normally, not ones that fail to play
			log.Printf("play %s: %v", m.track.label(), err)
			m.lastError = "playback failed : " + err.Error()

			// Skip the failed track to prevent the same error repeating every tick
			next, cmd := m.move(1)
			return next, tea.Batch(cmd, tick())
		}
		// The length mpv knows, so the history has it even for a local file whose
		// title said nothing. A stream has no length for mpv, so the one the
		// metadata brought is kept rather than thrown away for a zero.
		if m.length > 0 {
			m.track.Duration = m.length
		}
		logSong(m.db, m.track)
		next, cmd := m.move(1)
		return next, tea.Batch(cmd, tick())
	}
	return m, tick()
}

// A message on the display for a couple of seconds.
func (m *model) say(msg string) {
	m.notice = msg
	m.noticeUntil = time.Now().Add(2 * time.Second)
}

func (m model) onTrackOpened(msg trackOpenedMsg) (tea.Model, tea.Cmd) {
	m.loading = false

	if msg.err != nil {
		log.Printf("open %s: %v", m.track.label(), msg.err)
		m.lastError = "Could not play " + m.track.label()
		return m.move(1) // carry on rather than sitting on a dead screen
	}

	m.lastError = ""

	// The genre lookup can finish while the audio is still opening. Keep what
	// it found, or the opened track would overwrite it with the copy that has
	// no genres yet.
	if len(m.track.Genres) > 0 {
		msg.track.Genres = m.track.Genres
	}

	// What we learned about the music, on to the track playing and to the queue
	// behind it, so the next track keeps it.
	if len(m.queue) > 0 {
		m.queue[m.index%len(m.queue)] = msg.track
	}
	m.track = msg.track
	m.track.fillFromTitle()

	if m.player != nil {
		// The model's own volume, so a new track does not reset the level.
		m.player.SetVolume(m.soundVolume())
		// It loaded paused, so the sound starts now rather than a second early.
		m.player.Play()
	}

	return m, nil
}

func (m model) onSearched(msg searchedMsg) (tea.Model, tea.Cmd) {
	// The user pressed esc and left while this was out, so this answer is stale.
	if !m.searching {
		return m, nil
	}
	m.searching = false

	if msg.err != nil {
		m.say("Search failed: " + msg.err.Error())
		m.mode = modeMenu
		return m, nil
	}
	if len(msg.videos) == 0 {
		m.say("No videos found.")
		m.mode = modeMenu
		return m, nil
	}

	// A result from "Stream" is ready to play as it is; one from "Online" has to
	// be downloaded first.
	items := make([]item, 0, len(msg.videos))
	for _, v := range msg.videos {
		row := item{title: v.Title, track: Track{ID: v.ID, Title: v.Title}}
		row.track.fillFromTitle()
		row.track.ArtistHint = strings.TrimSpace(m.searchArtist)
		if m.searchWasStream {
			row.track.PageURL = "https://www.youtube.com/watch?v=" + v.ID
			row.track.Stream = true
		} else {
			row.needsDownload = true
		}
		items = append(items, row)
	}

	m.items = items
	m.itemCursor = 0
	m.mode = modeResults
	return m, nil
}

// Queues the downloaded track without interrupting playback

func (m model) onDownloaded(msg downloadedMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		m.say("download failed: " + msg.err.Error())
		m.mode = modeMenu
		return m, nil
	}
	if msg.forQueue {
		return m.enqueue(msg.track)
	}
	return m.playQueue([]Track{msg.track})
}

// ==================== draw.go ====================

// The drawing: the styles, and the functions that turn the model into the lines
// that go on the terminal. Every function here answers a string and reads
// nothing but the model.
//
// The screen is one fixed shape, the same on every mode:
//
//	+--------------------------------------------------+
//	| Ektara                                          |  <- title, one line
//	+--------+-----------------+  +-------------------+
//	| menu   |  whatever this  |  | song info: cover  |
//	| on the |  mode is about  |  | metadata, player, |
//	| left   |                 |  | up next           |
//	+--------+-----------------+  +-------------------+
//
// The player lives in the right sidebar, not along the bottom, so the
// cover gets the whole height of the screen. Only the middle box changes
// from mode to mode. On a terminal too narrow for the sidebar the player
// falls back to a bar along the bottom, so its controls never vanish.
// The heights and widths, as plain numbers so the arithmetic can be read off the
// drawing above.
const (
	titleHeight = 1

	// The bar along the bottom, counting the line of border above it: five lines
	// of text and that border. lipgloss counts the border as part of the height,
	// so getting this wrong leaves the bottom row unpainted.
	playerBlockHeight = 6

	centerControlsHeight = 4

	// The menu column, padding included.
	sidebarWidth = 18

	// The right-hand sidebar: song info, the player and up next. Its width is
	// worked out in playerWidth, about two fifths of the terminal, so it
	// grows with the screen instead of leaving a big screen with a thumbnail
	// no larger than a small one has.
	playerMinWidth = 36
	playerMaxWidth = 58

	// The least room the middle box is worth having. Below this it has to start
	// clipping its own text, so a side column is dropped instead.
	narrowestContent = 28
)

// How wide the right-hand sidebar is, padding included: about two fifths of
// the terminal, clamped, so a song title and a thumbnail have room on a big
// screen without eating a small one.
func (m model) playerWidth() int {
	if m.width == 0 {
		return 44
	}
	w := m.width * 2 / 5
	if w < playerMinWidth {
		w = playerMinWidth
	}
	if w > playerMaxWidth {
		w = playerMaxWidth
	}
	return w
}

// Whether there is room for the song-info sidebar beside the content. It is
// the more important of the two side columns, so the menu gives way to it.
func (m model) showPlayer() bool {
	if m.width == 0 {
		return true // before the size is known: the first frame is nearly always normal
	}
	return m.width >= playerMinWidth+10
}

// Whether there is room for the menu down the left as well as the content and
// the song-info sidebar beside it. On a narrow terminal the menu goes away.
func (m model) showSidebar() bool {
	if m.width == 0 {
		return true
	}
	need := sidebarWidth + narrowestContent
	if m.showPlayer() {
		need += m.playerWidth()
	}
	return m.width >= need
}

// How many columns the middle box gets. Until the terminal has said how big it is
// this is a made up number.
func (m model) contentWidth() int {
	if m.width == 0 {
		return 60
	}
	w := m.width
	if m.showSidebar() {
		w -= sidebarWidth
	}
	if m.showPlayer() {
		w -= m.playerWidth()
	}

	// A floor, so the box is never so narrow that a two letter name is the longest
	// thing that fits.
	if w < 10 {
		w = 10
	}
	if w > m.width {
		return m.width
	}
	return w
}

// How many lines the middle box has, once the title has taken its line. With
// the song-info sidebar up the player takes no height at all; only the narrow
// fallback, where the player is a bar along the bottom, spends those lines.
func (m model) bodyHeight() int {
	if m.height == 0 {
		return 20
	}
	h := m.height - titleHeight
	if !m.showPlayer() {
		h -= playerBlockHeight
	}
	if h < 1 {
		return 1
	}
	return h
}

// How many lines a screen may actually write: the box, less its own padding above
// and below, less whatever the errors take at the bottom. Every screen sizes
// itself from this and the frame draws the box at bodyHeight, so they have to
// agree.
func (m model) contentHeight() int {
	if !m.showPlayer() {
		return m.bodyHeight()
	}
	h := m.bodyHeight() - centerControlsHeight
	if h < 1 {
		return 1
	}
	return h
}

func (m model) drawRows() int {
	rows := m.contentHeight() - 2 - m.errorRows()
	if rows < 1 {
		return 1
	}
	return rows
}

// The one colour that means "this is the important thing on screen": the title
// bar, and the row the cursor is on.
const accent = "#7C5CFF"

// Kept in one place so the colours can be changed without hunting through the
// drawing code.
var (
	titleStyle = lipgloss.NewStyle().
			Height(titleHeight).
			Padding(0, 1).
			Bold(true).
			Foreground(lipgloss.Color("#100909")).
			Background(lipgloss.Color(accent))

	sidebarStyle = lipgloss.NewStyle().
			Width(sidebarWidth).
			Padding(1, 1).
			Foreground(lipgloss.Color("#FFFFFF")).
			Background(lipgloss.Color("#1E1414"))

	// The middle box. The cover art needs this background too, because a braille
	// character is mostly gaps between its dots: without one of its own every gap
	// shows whatever is behind the drawing.
	contentPanel = lipgloss.Color("#160F0F")

	contentStyle = lipgloss.NewStyle().
			Padding(1, 2).
			Foreground(lipgloss.Color("#FFFFFF")).
			Background(contentPanel)

	// The bar along the bottom. The border needs this as well as the text: a border
	// with no background of its own leaves the whole row showing the terminal's
	// own background as a bright band across the bottom of the screen.
	playerPanel = lipgloss.Color("#1E1414")

	playerStyle = lipgloss.NewStyle().
			Padding(0, 2).
			Foreground(lipgloss.Color("#FFFFFF")).
			Background(playerPanel).
			BorderTop(true).
			BorderStyle(lipgloss.NormalBorder()).
			BorderForeground(lipgloss.Color("#3D2C2C")).
			BorderBackground(playerPanel)

	// The column on the right, the same near black as the menu on the left. Its
	// width depends on the terminal, so its style is built in frame.
	queuePanel = lipgloss.Color("#1E1414")

	titleTextStyle = lipgloss.NewStyle().Bold(true)
	dimStyle       = lipgloss.NewStyle().Foreground(lipgloss.Color("#808080"))
	cursorStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color(accent))
	errorStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("#FF6B6B"))
	greetingStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("#C4B5FD"))
	artistStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("#8BC34A"))
)

// fg writes s in the style's colour without closing the colour afterwards.
//
// A lipgloss style ends every run of text with a full reset, and a full reset takes
// the background with it, so whatever comes after on the same line goes back to
// the terminal's own background. The reset goes back at the very end of the whole
// frame instead, once, in frame().
func fg(style lipgloss.Style, s string) string {
	if s == "" {
		return ""
	}
	return strings.TrimRight(style.Render(s), reset)
}

// Puts every attribute back to its default.
const reset = "\x1b[m"

// A reset at the end of every line of a block of text.
//
// fg() leaves the colour open so a box background survives to the end of the
// line, which does not work across a line: lipgloss word-wraps a block before
// styling it and its wrapper re-states any style still open at a newline.
//
// The reset goes before the newline rather than after, so it closes the run of
// text rather than the padding lipgloss adds afterwards.
func closeLines(s string) string {
	if !strings.Contains(s, "\x1b[") {
		return s
	}

	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = line + reset
	}
	return strings.Join(lines, "\n")
}

// The fixed parts around whatever the current mode drew. Every screen function
// below ends by calling this, so no screen has to remember that the title,
// the menu and the song-info sidebar exist.
//
// The errors go on here rather than on each screen, because the box is cut off at
// the bottom, so anything a screen drew last is the first thing cut.
func (m model) frame(content string) string {
	name := m.appName
	if name == "" {
		name = "Ektara"
	}
	title := titleStyle.Width(m.width).Render("  " + clip(name, 24) + " - diwali update")
	panel := contentStyle.
		Width(m.contentWidth()).
		Height(m.contentHeight()).
		MaxHeight(m.contentHeight()).
		Render(closeLines(content + m.errors()))
	if m.showPlayer() {
		controls := playerStyle.
			Width(m.contentWidth()).
			Height(centerControlsHeight).
			Render(closeLines(m.drawCenterInfo()))
		panel = lipgloss.JoinVertical(lipgloss.Left, panel, controls)
	}
	rightStyle := lipgloss.NewStyle().
		Width(m.playerWidth()).
		Padding(1, 1).
		Foreground(lipgloss.Color("#FFFFFF")).
		Background(queuePanel)
	body := panel
	switch {
	case m.showSidebar() && m.showPlayer():
		sidebar := sidebarStyle.Height(m.bodyHeight()).MaxHeight(m.bodyHeight()).Render(closeLines(m.drawSidebar()))
		right := rightStyle.Height(m.bodyHeight()).MaxHeight(m.bodyHeight()).Render(closeLines(m.drawPlayerSidebar()))
		body = lipgloss.JoinHorizontal(lipgloss.Top, sidebar, panel, right)
	case m.showPlayer():
		right := rightStyle.Height(m.bodyHeight()).MaxHeight(m.bodyHeight()).Render(closeLines(m.drawPlayerSidebar()))
		body = lipgloss.JoinHorizontal(lipgloss.Top, panel, right)
	case m.showSidebar():
		sidebar := sidebarStyle.Height(m.bodyHeight()).MaxHeight(m.bodyHeight()).Render(closeLines(m.drawSidebar()))
		body = lipgloss.JoinHorizontal(lipgloss.Top, sidebar, panel)
	}
	if !m.showPlayer() {
		player := playerStyle.Width(m.width).Height(playerBlockHeight).Render(closeLines(m.drawPlayerBar()))
		return lipgloss.JoinVertical(lipgloss.Left, title, body, player) + reset
	}
	return lipgloss.JoinVertical(lipgloss.Left, title, body) + reset
}

func (m model) drawSidebar() string {

	var b strings.Builder

	b.WriteString(fg(dimStyle, "MENU") + "\n\n")

	for i, text := range menuItems {
		marker := "  "
		line := text
		if i == m.menuCursor && (m.mode == modeMenu || m.mode == modeHome) {
			marker = fg(cursorStyle, "▸ ")
			line = fg(cursorStyle, text)
		}
		b.WriteString(marker + line + "\n")
	}

	return b.String()
}

func (m model) drawPlayerSidebar() string {
	inside := m.playerWidth() - 4
	if inside < 10 {
		inside = 10
	}
	var b strings.Builder
	b.WriteString(fg(dimStyle, "SONG INFO") + "\n\n")
	b.WriteString(m.sidebarArt() + "\n")
	if m.track.Title == "" {
		b.WriteString(fg(titleTextStyle, clip("Nothing playing", inside)) + "\n")
		b.WriteString(fg(dimStyle, clip("Pick something to play.", inside)) + "\n\n")
	} else {
		// The song on its own, not the video title: the title is
		// "Artist - Song", and with the artist on its own line below
		// that would put the artist on the screen twice.
		b.WriteString(fg(titleTextStyle, clip(m.track.name(), inside)) + "\n")
		b.WriteString(fg(artistStyle, clip(m.track.Artist, inside)) + "\n")
		// The album and genres without the artist: he is on the line
		// above, so adding him again here, as metaLine does, put him
		// on the screen three times with the title.
		meta := m.metaLineWithoutArtist()
		if meta == "" {
			meta = m.subtitle()
		}
		b.WriteString(fg(dimStyle, clip(meta, inside)) + "\n")
		if m.subtitle() != "" && m.metaLineWithoutArtist() != "" {
			b.WriteString(fg(dimStyle, clip(m.subtitle(), inside)) + "\n")
		}
		b.WriteString("\n")
	}
	b.WriteString(m.drawSidebarTransport(inside) + "\n\n")
	b.WriteString(m.drawQueue(inside))
	return b.String()
}

func (m model) sidebarArt() string {
	rows := m.artRows()
	if rows < 1 {
		return ""
	}
	// the terminal paints the picture over this space
	if m.artImage && m.artKey == artKey(m.track, m.artWidth()) {
		return strings.Repeat("\n", rows-1)
	}
	if m.track.Title == "" {
		return coverArt(m.artWidth())
	}
	if art := m.trackArt(); art != "" {
		return art
	}
	var b strings.Builder
	label := "no cover"
	if m.loading {
		label = spinFrame(m.spin) + " loading..."
	}
	b.WriteString(fg(dimStyle, label) + "\n")
	for i := 1; i < rows; i++ {
		b.WriteString("\n")
	}
	return b.String()
}

func (m model) drawSidebarTransport(inside int) string {
	var b strings.Builder
	if m.track.Title != "" && m.loading {
		b.WriteString(fg(dimStyle, clip(spinFrame(m.spin)+" Loading "+m.track.Title, inside)) + "\n")
		b.WriteString(fg(dimStyle, clip("esc back", inside)))
		return b.String()
	}
	icon := "▶"
	if m.paused {
		icon = "❚❚"
	}
	times := fmt.Sprintf("%s / %s", clock(m.elapsed), clock(m.length))
	row := fmt.Sprintf("%s  %s  %s", icon, seekBar(m.elapsed, m.length, m.barWidthFor(inside)), times)
	b.WriteString(clip(row, inside) + "\n\n")
	volume := fmt.Sprintf("vol %s %3d%%", volumeBar(m.soundVolume(), 8), int(m.volume*100+0.5))
	if m.muted {
		volume = fmt.Sprintf("vol %s%3d%% muted", volumeBar(0, 8), int(m.volume*100+0.5))
	}
	buttons := "a prev  d next"
	if gap := inside - lipgloss.Width(volume) - lipgloss.Width(buttons); gap >= 1 {
		volume += strings.Repeat(" ", gap) + buttons
	}
	b.WriteString(clip(volume, inside))
	return b.String()
}

func (m model) drawCenterInfo() string {
	inside := m.contentWidth() - 4
	if inside < 10 {
		inside = 10
	}
	var b strings.Builder
	if m.track.Title != "" && m.loading {
		b.WriteString(m.centred(clip(m.track.Title, inside), inside) + "\n")
		b.WriteString(m.centred("esc back", inside))
		return b.String()
	}
	b.WriteString(fg(dimStyle, m.centred(clip("← → seek · a/d prev/next · p pause", inside), inside)) + "\n")
	b.WriteString(fg(dimStyle, m.centred(clip(fmt.Sprintf("s shuffle %s · r repeat %s · l lyrics · q back · m mute", onOff(m.opts.shuffle), onOff(m.opts.repeat)), inside), inside)) + "\n")
	last := ""
	if len(m.queue) > 1 {
		last = fmt.Sprintf("queue: %d tracks", len(m.queue))
	}
	if m.notice != "" {
		last = m.notice
	}
	b.WriteString(m.centred(last, inside))
	return b.String()
}

func (m model) barWidthFor(inside int) int {
	w := inside - 2 - 4 - 5 - 3 - 5
	if w < 10 {
		return 10
	}
	return w
}

func (m model) drawQueue(inside int) string {
	var b strings.Builder
	if len(m.queue) == 0 {
		b.WriteString(fg(dimStyle, "UP NEXT") + "\n\n")
		b.WriteString(fg(dimStyle, "Nothing queued."))
		return b.String()
	}
	b.WriteString(fg(dimStyle, "NOW PLAYING") + "\n\n")
	b.WriteString(m.queueLine(m.index, true, inside) + "\n\n")
	b.WriteString(fg(dimStyle, fmt.Sprintf("UP NEXT (%d)", len(m.queue)-1)) + "\n\n")
	start, rows := queueWindow(m.queue, m.index, m.queueRows())
	for i := range rows {
		if start+i == m.index {
			continue
		}
		b.WriteString(m.queueLine(start+i, false, inside) + "\n")
	}
	return b.String()
}

func (m model) queueLine(i int, nowPlaying bool, inside int) string {
	marker := "  "
	if nowPlaying {
		marker = fg(cursorStyle, "▸ ")
	}
	number := fg(dimStyle, fmt.Sprintf("%2d. ", i+1))
	return marker + number + clip(m.queue[i].Title, inside-6)
}

// The bar along the bottom. Always drawn, even with nothing playing, so the screen
// keeps the same shape from the menu onwards.
//
// Also where every notice is shown, on every screen.
func (m model) drawPlayerBar() string {
	// Clip lines to the bar's width to prevent wrapping and pushing content off-screen.
	inside := m.width - 4 // two for the padding, two to spare

	var b strings.Builder

	// Show loading status on the bar so it doesn't look frozen, and limit it to five lines to keep the screen visible
	if m.track.Title != "" && m.loading {
		b.WriteString(m.centred(clip(m.track.Title, inside), inside) + "\n")
		b.WriteString(m.drawPlayerKeys(inside) + "\n")
		b.WriteString(m.drawTransport(inside) + "\n")
		b.WriteString(m.centred("esc back", inside))
		return b.String()
	}

	// Before anything has played there is no track, so the bar says so rather than
	// showing a row of zeroes.
	if m.track.Title == "" {
		b.WriteString("Nothing playing\n\n")
		b.WriteString(m.drawPlayerKeys(inside) + "\n")
		b.WriteString(m.drawTransport(inside) + "\n")
		b.WriteString(clip(m.notice, inside))
		return b.String()
	}

	// The title first and centred, because it is the one thing on the bar that is
	// about the music rather than about the controls.
	b.WriteString(m.centred(m.track.Title, inside) + "\n")

	// The icon says whether sound is coming out, because the elapsed time carries
	// on while paused and that on its own looks like a broken bar.
	icon := "▶"
	if m.paused {
		icon = "❚❚"
	}

	times := fmt.Sprintf("%s / %s", clock(m.elapsed), clock(m.length))
	row := fmt.Sprintf("%s  %s  %s", icon, seekBar(m.elapsed, m.length, m.barWidth()), times)
	b.WriteString(m.centred(row, inside) + "\n")

	// Below the bar: the keys, then the volume and the transport buttons.
	b.WriteString(m.drawPlayerKeys(inside) + "\n")
	b.WriteString(m.drawTransport(inside) + "\n")

	// the last line is for whatever the player has just been told, such as
	// "volume 60%", or the queue count when there is nothing newer
	last := ""
	if len(m.queue) > 1 {
		last = fmt.Sprintf("queue: %d tracks", len(m.queue))
	}
	if m.notice != "" {
		last = m.notice
	}
	b.WriteString(m.centred(last, inside))

	return b.String()
}

// The line of key hints under the progress bar.
//
// The text is centred first and coloured afterwards, and the order matters: a
// full reset clears the background as well as the foreground, so styling first
// left the padding spaces with no background at all.
func (m model) drawPlayerKeys(inside int) string {
	return fg(dimStyle, m.centred(clip(m.keyHints(), inside), inside))
}

// The line under the keys: the volume on the left, previous and next on the right.
//
// The buttons name the key that presses them rather than being icons, so the row
// explains itself and every character in it is one column wide.
func (m model) drawTransport(inside int) string {
	// no speaker glyph: a speaker is one of the wide emoji and takes two columns
	volume := fmt.Sprintf("vol %s %3d%%", volumeBar(m.soundVolume(), 10), int(m.volume*100+0.5))
	if m.muted {
		volume = fmt.Sprintf("vol %s%3d%% muted", volumeBar(0, 10), int(m.volume*100+0.5))
	}

	buttons := "prev (a)   next (d)"

	// A narrow terminal has room for the volume or the buttons but not both, and
	// the volume is the one worth keeping.
	gap := inside - lipgloss.Width(volume) - lipgloss.Width(buttons)
	if gap < 1 {
		return clip(volume, inside)
	}

	return clip(volume+strings.Repeat(" ", gap)+buttons, inside)
}

// s in the middle of a line width columns wide.
//
// Clips first, and centres with spaces rather than lipgloss, so the result is a
// plain string of a known width.
func (m model) centred(s string, width int) string {
	s = clip(s, width)

	space := width - lipgloss.Width(s)
	if space <= 0 {
		return s
	}

	left := space / 2
	return strings.Repeat(" ", left) + s + strings.Repeat(" ", space-left)
}

// A bar for the volume, so the level can be seen rather than read.
//
// Light and dark shades, which are one column wide in every terminal. The full
// block is not: East Asian ambiguous, so it takes two columns in some of them.
func volumeBar(level float64, width int) string {
	if width < 1 {
		return ""
	}
	if level < 0 {
		level = 0
	}
	if level > 1 {
		level = 1
	}

	full := int(level*float64(width) + 0.5)
	if full > width {
		full = width
	}
	if full < 0 {
		full = 0
	}

	return strings.Repeat("▓", full) + strings.Repeat("░", width-full)
}

// How wide the progress bar can be. It shares a line with the icon and the two
// clock times, so it gets whatever is left over.
func (m model) barWidth() int {
	// 2 for the padding, 2 for the icon, 4 for the spaces around the bar, and
	// 5 each for the two times and the " / " between them
	w := m.width - 2 - 2 - 4 - 5 - 3 - 5
	if w < 10 {
		return 10
	}
	return w
}

// The first screen: the greeting, the cover, and the recently played list. The
// choices are in the sidebar, so they are not repeated here.
func (m model) drawMenu() string {
	var b strings.Builder

	// The greeting is clipped: one line in the pool is long enough to wrap on a
	// narrow terminal, and a wrapped line takes a row the box did not give it.
	b.WriteString(fg(greetingStyle, clip(m.greeting, m.contentWidth()-6)) + "\n\n")
	b.WriteString(m.drawHomeRecent())

	return m.frame(b.String())
}

// The home screen: just the current time for now.
func (m model) drawHome() string {
	var b strings.Builder

	now := time.Now()
	b.WriteString(fg(titleTextStyle, "Home") + "\n\n")
	b.WriteString(fg(greetingStyle, now.Format("15:04:05")) + "\n")
	b.WriteString(fg(dimStyle, now.Format("Monday, 02 January 2006")) + "\n\n")
	b.WriteString(fg(dimStyle, "esc back") + "\n")
	// so there will be playlists
	// ah man this has become so complex to work with now

	return m.frame(b.String())
}

// The "recently played" block on the first screen: the history the program was
// started with, newest first, cut to whatever rows are left over after the cover.
func (m model) drawHomeRecent() string {
	if len(m.recent) == 0 {
		return fg(dimStyle, "Nothing played yet. Pick Download or Offline to start.")
	}

	rows := m.drawRows() - 3
	if rows < 1 {
		return ""
	}

	var b strings.Builder
	b.WriteString(fg(titleTextStyle, "RECENTLY PLAYED") + "\n")

	n := len(m.recent)
	if n > rows {
		n = rows
	}

	for _, t := range m.recent[:n] {
		b.WriteString("  " + clip(t.Title, m.contentWidth()-6) + "\n")
	}

	// say how much was left out, so a short list is not mistaken for all of it
	if len(m.recent) > n {
		b.WriteString(fg(dimStyle, fmt.Sprintf("  and %d more", len(m.recent)-n)) + "\n")
	}

	return b.String()
}

func (m model) sidebarArtRows() int {
	rows := m.bodyHeight() - 13
	if rows < 1 {
		return 1
	}
	return rows
}

// Turns the rows the art is allowed into the width to draw it at.
//
// A thumbnail is 16:9, so on screen it is wider than it is tall. The ratio lives
// in the asciiart package, which is where the picture is cropped and drawn.
func artWidthFor(rows, contentWidth int) int {
	w := asciiart.WidthFor(rows)

	// a cap, so a tall terminal does not get a picture wider than the screen, and
	// a floor, so a narrow one does not get a picture with no room for it
	if w > 64 {
		w = 64
	}
	if w > contentWidth-6 {
		w = contentWidth - 6
	}
	if w < 8 {
		return 0 // too narrow for a picture worth drawing, so nothing is drawn
	}
	return w
}

// The command that fetches and draws the cover for the track playing now, at the
// size the screen wants it. Asked for whenever the track or the terminal changes.
func (m model) wantArt() tea.Cmd {
	return artCmd(m.track, m.artWidth(), m.artRows())
}

// The width the cover should be drawn at on the current screen: the player screen
// gives it half the box, the menu screen the lot of it.
func (m model) artWidth() int {
	if !m.showPlayer() {
		return 0
	}
	return artWidthFor(m.sidebarArtRows(), m.playerWidth()+2)
}

// The rows the cover takes: the real image's own shape when the terminal draws
// it, the whole budget when it is drawn as text.
func (m model) artRows() int {
	if !kittySupported() {
		return m.sidebarArtRows()
	}
	return asciiart.RowsFor(m.artWidth())
}

// The top left cell of the cover in the composed frame.
func (m model) artOrigin() (col, row int, ok bool) {
	if m.width == 0 || !m.showPlayer() {
		return 0, 0, false
	}

	col = 1
	if m.showSidebar() {
		col += lipgloss.Width(sidebarStyle.Render(""))
	}
	col += lipgloss.Width(contentStyle.Width(m.contentWidth()).Render(""))

	// title, the right column's top padding, "SONG INFO" and the blank line
	row = titleHeight + 3

	return col, row, true
}

// The top left cell of the real image: the art's origin, moved right so the
// picture sits centred in the sidebar.
func (m model) artImageOrigin() (col, row int, ok bool) {
	col, row, ok = m.artOrigin()
	if !ok {
		return 0, 0, false
	}
	if pad := (m.playerWidth() - 2 - m.artWidth()) / 2; pad > 0 {
		col += pad
	}
	return col, row, true
}

// The fallback cover, kept in the binary so the first screen has a picture to show
// before anything is playing.
//
//go:embed assets/cover.jpg
var coverJPG []byte

// The drawn fallback, one copy per width it has been drawn at. The screen is
// redrawn ten times a second and each redraw would otherwise turn the picture into
// text all over again.
var cover = struct {
	sync.Mutex
	byWidth map[int]string
}{byWidth: map[int]string{}}

// The fallback cover drawn to the given width, or nothing at all when there is no
// room for one.
func coverArt(width int) string {
	if width < 8 {
		return ""
	}

	cover.Lock()
	defer cover.Unlock()

	if art, ok := cover.byWidth[width]; ok {
		return art
	}

	// a picture that will not draw should leave a gap, not stop the program
	art := "[no cover]"
	if img, _, err := image.Decode(bytes.NewReader(coverJPG)); err == nil {
		if drawn, err := asciiart.Render(img, asciiart.Options{
			Width:      width,
			Color:      true,
			Mode:       asciiart.Braille,
			Trim:       true,
			Background: contentPanel,
		}); err == nil {
			art = drawn
		}
	}

	cover.byWidth[width] = art
	return art
}

// The cover of the track playing, drawn as text, or the empty string if it has not
// arrived yet.
//
// Only shown when it was drawn for this track at this width, so a drawing that was
// on its way when the track changed is not shown against the new one.
func (m model) trackArt() string {
	if m.art == "" {
		return ""
	}
	if m.artKey != artKey(m.track, m.artWidth()) {
		return ""
	}
	return m.art
}

// The typing screen. The same box for a name and for a number; the prompt says
// which.
func (m model) drawSearch() string {
	prompt := "Search YouTube for: "
	if m.askingCount {
		prompt = "How many tracks? "
	}

	var b strings.Builder
	b.WriteString(fg(titleTextStyle, prompt) + "\n\n")
	if m.askingCount {
		b.WriteString("  " + fg(cursorStyle, m.searchInput) + "▌\n\n")
	} else {
		b.WriteString("  " + m.searchField("song:  ", m.searchInput, m.searchFocus == 0) + "\n")
		b.WriteString("  " + m.searchField("artist:", m.searchArtist, m.searchFocus == 1) + fg(dimStyle, " optional") + "\n\n")
	}

	// while the search is out, show that something is happening
	if m.searching {
		b.WriteString("  " + spinFrame(m.spin) + " Searching...\n")
	} else if m.askingCount {
		b.WriteString(fg(dimStyle, "enter confirm, backspace erase, esc back") + "\n")
	} else {
		b.WriteString(fg(dimStyle, "enter confirm, tab song/artist, backspace erase, esc back") + "\n")
	}

	return m.frame(b.String())
}

// One search field, with the cursor when it has the focus.
func (m model) searchField(label, value string, focused bool) string {
	if focused {
		return fg(dimStyle, label+" ") + fg(cursorStyle, value) + "▌"
	}
	return fg(dimStyle, label+" ") + value
}

// The busy animation.
var spinFrames = []string{"|", "/", "-", "\\"}

// The frame for a given tick count. The remainder keeps it inside the list, so the
// counter can grow forever.
func spinFrame(n int) string {
	return spinFrames[n%len(spinFrames)]
}

// The heading for whichever list is showing.
func (m model) itemsTitle() string {
	switch m.mode {
	case modeResults:
		return "Results"
	case modeFiles:
		return "Files in your library"
	case modeHistory:
		return "History"
	}
	return ""
}

func (m model) drawItems() string {
	var b strings.Builder
	b.WriteString(fg(titleTextStyle, m.itemsTitle()) + "\n\n")

	// Only the rows near the cursor are drawn. The history can be hundreds of songs
	// long, so the list scrolls instead.
	start, count := listWindow(len(m.items), m.itemCursor, m.listRows())

	for i := 0; i < count; i++ {
		it := m.items[start+i]

		// Clipped before it is coloured, never after: clipping a coloured string
		// cuts through the middle of an escape sequence.
		title := clip(it.title, m.contentWidth()-6)

		marker := "  "
		if start+i == m.itemCursor {
			marker = fg(cursorStyle, "▸ ")
			title = fg(cursorStyle, title)
		}
		b.WriteString(marker + title + "\n")
	}

	// A count, so it is obvious the list continues past the bottom. Only shown when
	// there is more than fits, because "1 of 1" is just noise.
	//
	// The blank line is written outside the colour: a styled string that starts
	// with a newline puts its colour code at the end of the line above.
	if len(m.items) > count {
		b.WriteString("\n")
		b.WriteString(fg(dimStyle, fmt.Sprintf("  showing %d-%d of %d",
			start+1, start+count, len(m.items))) + "\n")
	}

	b.WriteString("\n" + fg(dimStyle, "up/down move, enter play, e add to queue, esc back") + "\n")

	return m.frame(b.String())
}

// How many list rows fit. The box spends five lines on the padding, the heading,
// the blank line under it, the blank line above the key hint and the hint itself,
// and two more on the count.
//
// The floor is one rather than three, because on a short terminal the box itself
// may only have a line or two.
func (m model) listRows() int {
	n := m.drawRows() - 7
	if n < 1 {
		return 1
	}
	return n
}

// Picks the range of rows to draw, keeping the cursor inside it.
//
// total is how many rows there are, cursor which one is highlighted, max how many
// fit. Returns the index of the first row drawn and how many rows are in the
// window.
func listWindow(total, cursor, max int) (start, rows int) {
	if total <= max {
		return 0, total
	}

	// start half a screen above the cursor, so it sits near the middle
	start = cursor - max/2
	if start < 0 {
		start = 0
	}
	if start > total-max {
		start = total - max
	}
	return start, max
}

// The full screen for a track that is playing. The bar along the bottom says the
// same thing in fewer lines, so this is where the cover goes.
func (m model) drawPlayer() string {
	// the loading screen is a different box, so a slow track says plainly that it
	// is still starting
	if m.loading {
		var b strings.Builder
		b.WriteString(fg(titleTextStyle, "Loading "+m.track.Title) + "\n\n")
		return m.frame(b.String())
	}

	// This screen is the cover and where the track came from. The keys, the volume
	// and the transport are on the bar along the bottom, and the queue is in the
	// column on the right.
	//
	// The picture arrives from the network a moment after the track does, so this
	// is usually an empty gap for the first second. Nothing is shown in that gap
	// rather than the fallback picture: the fallback next to a real song would say
	// the wrong thing about which song it is.
	var b strings.Builder

	b.WriteString(fg(titleTextStyle, clip("♪ "+m.track.name(), m.contentWidth()-6)) + "\n")
	b.WriteString(fg(dimStyle, clip(m.metaLine(), m.contentWidth()-6)) + "\n")
	b.WriteString(fg(dimStyle, clip(m.subtitle(), m.contentWidth()-6)) + "\n\n")

	b.WriteString(m.drawQueue(m.contentWidth()-6) + "\n")

	return m.frame(b.String())
}

// How many lines the queue column spends on the tracks still to come: a heading, a
// blank line, and the tracks themselves.
//
// Zero when there is nothing queued, and at most five tracks however long the
// queue is, because a column that runs the height of the screen is not a list any
// more.
func (m model) queueRows() int {
	if len(m.queue) <= 1 {
		return 0
	}
	n := len(m.queue) - 1 // the one playing is not in this list
	if n > 5 {
		n = 5
	}
	return n + 2
}

// Whatever has gone wrong and is still true: the last failure, which stays until
// something replaces it. The frame puts this on the bottom of the middle box.
func (m model) errors() string {
	if m.lastError == "" {
		return ""
	}
	return "\n" + fg(errorStyle, clip(m.lastError, m.contentWidth()-4))
}

// How many lines errors() will draw: a blank line and the message, so two, or
// none when there is nothing to say.
//
// Only a failure is counted. A notice goes in the player bar, so it costs the
// middle box nothing and the cover does not change size on every key press.
func (m model) errorRows() int {
	if m.lastError == "" {
		return 0
	}
	return 2
}

// The second line of the player: the youtube link for a stream, and the file it
// came from for a local mp3.
func (m model) subtitle() string {
	if m.track.Stream {
		return m.track.PageURL
	}
	return m.track.Filename
}

// The line under the title: who made it, what it is on, what it sounds like.
//
// Drawn whether there is anything to say or not, because the line takes up the
// same room either way and the cover must not change size when the answer
// arrives.
func (m model) metaLine() string {
	return m.metaLineWith(true)
}

// The meta line without the artist, for a screen that already printed the
// artist on its own line.
func (m model) metaLineWithoutArtist() string {
	return m.metaLineWith(false)
}

func (m model) metaLineWith(includeArtist bool) string {
	bits := []string{}
	if includeArtist && m.track.Artist != "" {
		bits = append(bits, m.track.Artist)
	}
	if m.track.Album != "" {
		bits = append(bits, m.track.Album)
	}
	if len(m.track.Genres) > 0 {
		bits = append(bits, strings.Join(m.track.Genres, ", "))
	}
	return strings.Join(bits, " · ")
}

// The line of keys under the progress bar.
//
// The volume is not in here: the line below has a volume bar on it. s and r do
// show their state, because a key that does nothing visible is a key nobody
// presses twice.
func (m model) keyHints() string {
	return fmt.Sprintf("← → seek   a prev   d next   p pause   s shuffle %s   r repeat %s   l lyrics   q back",
		onOff(m.opts.shuffle), onOff(m.opts.repeat))
}

func tracksToItems(tracks []Track) []item {
	items := make([]item, 0, len(tracks))
	for _, t := range tracks {
		items = append(items, item{title: t.Title, track: t})
	}
	return items
}

// A line of text picked to suit the hour, so the first screen says something that
// is not the same all day.
//
// Called once, when the model is built, and the answer kept on the model.
func timeMsg() string {
	return timeMsgFor(time.Now().Hour())
}

// The greeting for a given hour, picked at random out of that hour's lines.
func timeMsgFor(hour int) string {
	pool := greetingPool(hour)
	return pool[rand.Intn(len(pool))]
}

// Every line that suits a given hour, so a test can check a greeting belongs to
// the hour it was meant for.
func greetingPool(hour int) []string {
	switch {
	case hour < 5:
		return []string{
			"I am the master of my fate, I am the captain of my soul.",
			"Hello darkness, my old friend.",
			"Do not go gentle into that good night.",
			"See you space cowboy...",
			"In the silence, I find myself.",
			"The night whispers secrets.",
		}

	case hour < 10:
		return []string{
			"Here comes the sun, and I say, it's all right.",
			"Wake up to reality.",
			"I love the smell of napalm in the morning.",
			"It's a new dawn, it's a new day.",
			"Every morning brings new opportunities.",
			"Rise and shine—the world awaits.",
		}

	case hour < 14:
		return []string{
			"It's high noon.",
			"Fortune favors the bold.",
			"There's a starman waiting in the sky.",
			"May the Force be with you.",
			"Peak performance unlocked.",
			"The world is your playground.",
		}

	case hour < 18:
		return []string{
			"The show must go on.",
			"We're gonna need a bigger boat.",
			"Fear is the mind-killer.",
			"Carry on my wayward son.",
			"Every ending is a new beginning.",
			"The best is yet to come.",
		}

	case hour < 22:
		return []string{
			"Why so serious?",
			"I am inevitable.",
			"Paint it black.",
			"The night is dark and full of terrors.",
			"Embrace the shadows within.",
			"What doesn't kill you makes you stronger.",
		}

	default:
		return []string{
			"I can do this all day.",
			"Turn off your mind, relax and float downstream.",
			"End? No, the journey doesn't end here.",
			"To infinity and beyond.",
			"In dreams, we are infinite.",
			"The night whispers secrets only you can hear.",
		}
	}
}

// A playing time as m:ss, or h:mm:ss once it is over an hour.
func clock(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	seconds := int(d.Seconds())
	if hours := seconds / 3600; hours > 0 {
		return fmt.Sprintf("%d:%02d:%02d", hours, seconds/60%60, seconds%60)
	}
	return fmt.Sprintf("%d:%02d", seconds/60, seconds%60)
}

// Whether a switch is on, in as few characters as possible.
func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// Marks the volume as silent, because the volume number stays where it was while
// mute is on.
func muted(b bool) string {
	if b {
		return " (muted)"
	}
	return ""
}

// The progress bar, with a pacman at the playback position. The pacman opens and
// closes its mouth as it goes, which is what makes the movement easy to follow
// while the track plays.
func seekBar(elapsed, length time.Duration, width int) string {
	// how far through, as a fraction between 0 and 1
	done := 0.0
	if length > 0 {
		done = float64(elapsed) / float64(length)
	}
	if done < 0 {
		done = 0
	}
	if done > 1 {
		done = 1
	}

	// the cell the pacman sits in, and whether its mouth is open right now
	at := int(done * float64(width))
	if at > width-1 {
		at = width - 1
	}
	pacman := 'c' // mouth closed
	if int(elapsed/(250*time.Millisecond))%2 == 0 {
		pacman = 'C' // mouth open, mid-chomp
	}

	bar := make([]rune, width)
	for i := range bar {
		switch {
		case i < at:
			bar[i] = '█' // already played
		case i == at:
			bar[i] = pacman
		default:
			bar[i] = '░' // still to come
		}
	}
	return string(bar)
}

// The part of the queue to show, at most max entries, with the track playing kept
// inside it.
func queueWindow(queue []Track, index, max int) (start int, rows []Track) {
	if len(queue) <= max {
		return 0, queue
	}
	start = index - max/2
	if start < 0 {
		start = 0
	}
	if start > len(queue)-max {
		start = len(queue) - max
	}
	return start, queue[start : start+max]
}

// Shortens s until it is n columns wide, ending in an ellipsis when it had to cut.
//
// Counts columns rather than letters, because lipgloss does too: a CJK or emoji
// rune takes two columns.
func clip(s string, n int) string {
	if lipgloss.Width(s) <= n {
		return s
	}
	// one column is kept for the ellipsis itself
	runes := []rune(s)
	for len(runes) > 0 && lipgloss.Width(string(runes)+"…") > n {
		runes = runes[:len(runes)-1]
	}
	return string(runes) + "…"
}

// Highlights and centres the current lyric line; untimed lyrics appear as plain text
func (m model) drawLyrics() string {
	var b strings.Builder
	b.WriteString(fg(titleTextStyle, "Lyrics") + "\n\n")
	switch {
	case m.lyricsLoading:
		b.WriteString("	" + spinFrame(m.spin) + fg(dimStyle, " looking for lyrics...") + "\n")
	case m.lyricsFailed:
		b.WriteString(fg(dimStyle, "	could not reach lrclib.net") + "\n")
	case m.lyrics.Instrumental:
		b.WriteString(fg(dimStyle, "	instrumental track mate, whatchu looking for") + "\n")
	case len(m.lyrics.Synced) > 0:
		b.WriteString(m.syncedLines() + "\n")
	case strings.TrimSpace(m.lyrics.Plain) != "":
		b.WriteString(m.plainLines() + "\n")
	default:
		// looked up and got nothing , answer = none
		b.WriteString(fg(dimStyle, "	no lyrics for this track") + "\n")

	}
	hint := "l or esc back"
	if len(m.lyrics.Synced) > 0 {
		hint += " · +/- timing · r reset"
	}
	b.WriteString("\n" + fg(dimStyle, hint) + "\n")
	return m.frame(b.String())
}

// The timed lines, with the one being sung picked out. It follows the music
// until the user scrolls, and then it stays where it was put.
func (m model) syncedLines() string {
	var b strings.Builder

	at := m.lyricAt()
	start := m.followStart()
	if m.lyricsPinned {
		start = max(0, min(m.lyricsTop, m.lyricsTopLimit()))
	}

	total := len(m.lyrics.Synced)
	for n := start; n < total && n < start+m.lyricsRows(); n++ {
		text := clip(m.lyrics.Synced[n].Text, m.contentWidth()-6)
		if n == at {
			b.WriteString(fg(cursorStyle, "▸ "+text) + "\n")
			continue
		}
		b.WriteString("  " + text + "\n")
	}
	return b.String()
}

// Where the timed block starts when it is following the music: the line being
// sung, kept near the middle.
func (m model) followStart() int {
	if len(m.lyrics.Synced) == 0 {
		return 0
	}
	cursor := m.lyricAt()
	if cursor < 0 {
		cursor = 0
	}
	start, _ := listWindow(len(m.lyrics.Synced), cursor, m.lyricsRows())
	return start
}

// The furthest the block can be scrolled while still filling the box.
func (m model) lyricsTopLimit() int {
	total := len(m.lyrics.Synced)
	if total == 0 {
		total = len(strings.Split(m.lyrics.Plain, "\n"))
	}
	return max(0, total-m.lyricsRows())
}

// Words without timings, as a block. There is nothing to follow, so it starts
// at the top and moves only when the arrows ask.
func (m model) plainLines() string {
	var b strings.Builder

	lines := strings.Split(m.lyrics.Plain, "\n")
	start := 0
	if m.lyricsPinned {
		start = max(0, min(m.lyricsTop, m.lyricsTopLimit()))
	}

	for i := start; i < len(lines) && i < start+m.lyricsRows(); i++ {
		b.WriteString("  " + clip(lines[i], m.contentWidth()-6) + "\n")
	}
	return b.String()
}

// Returns the current lyric line index, or -1 before the first line starts
func (m model) lyricAt() int {
	at := -1
	for i, line := range m.lyrics.Synced {
		if line.Time+m.lyricOffset > m.elapsed {
			break
		}
		at = i
	}
	return at
}

// Calculates available lyric lines after reserving space for the heading and footer
func (m model) lyricsRows() int {
	n := m.drawRows() - 4
	if n < 1 {
		return 1
	}
	return n
}

// ==================== player.go ====================

// One playable thing, either a local mp3 or a YouTube stream.
type Track struct {
	// The YouTube video id, empty for local files not downloaded from YouTube.
	ID string
	// What we show the user and report to Discord.
	Title string
	// The local mp3 to decode. Empty when Stream is true.
	Filename string
	// The canonical youtube.com/watch?v=... address, stored instead of the direct
	// media url because that carries an expiring token. Empty for local files,
	// which is also how a streamed row is told apart from a downloaded one.
	PageURL string
	// Play the audio over the network instead of from disk.
	Stream bool

	// What the music is, as far as we know: who made it, what it is on, what it
	// sounds like and how long it runs. Empty when nothing said.
	Artist string
	// The artist typed in the search box, used only when nothing else names one.
	ArtistHint string
	Album      string
	// The name of the song, which is not always the name of the video.
	Song     string
	Genres   []string
	Duration time.Duration
}

// Puts the queue in a random order, in place. Each track is swapped with a random
// other one, so every track is heard exactly once.
func shuffleQueue(queue []Track) {
	for i := range queue {
		j := rand.Intn(len(queue))
		queue[i], queue[j] = queue[j], queue[i]
	}
}

// The playback options the user can flip with a key while a track is playing.
type options struct {
	shuffle bool // play the queue in a random order
	repeat  bool // start the queue again once it ends
}

// Flips one of the options and says what it became, so the user can see the state
// without having to remember it.
func (o *options) toggle(name string, field *bool) string {
	*field = !*field
	return fmt.Sprintf("%s %s", name, onOff(*field))
}

// A short description of where the audio is coming from.
func (t Track) label() string {
	if t.Stream {
		return "stream: " + t.Title
	}
	return t.Filename
}

// openDB opens the songs database and makes sure the tables are there.
func openDB() (*sql.DB, error) {
	path, err := dbPath()
	if err != nil {
		return nil, err
	}

	// Older versions kept the database in whichever folder the program was started
	// from. Bring one across if the library has none.
	adoptLegacyDB(path)

	db, err := sql.Open("sqlite3", path+"?_foreign_keys=on")
	if err != nil {
		return nil, err
	}

	_, err = db.Exec(`
	CREATE TABLE IF NOT EXISTS songs(
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		id TEXT,
		name TEXT NOT NULL
	)
	`)
	if err != nil {
		db.Close()
		return nil, err
	}

	// url and title are only set for streamed tracks. An empty url marks a row as
	// a local file, so there is no separate flag column. The rest is what we know
	// about the music itself.
	for _, col := range []string{"url TEXT", "title TEXT", "artist TEXT", "album TEXT", "song TEXT", "genres TEXT", "duration INTEGER"} {
		if _, err := db.Exec("ALTER TABLE songs ADD COLUMN " + col); err != nil &&
			!strings.Contains(err.Error(), "duplicate column name") {
			log.Printf("migrate songs: %v", err)
		}
	}

	if err := initSearchCache(db); err != nil {
		db.Close()
		return nil, err
	}

	if err := initPlaylists(db); err != nil {
		db.Close()
		return nil, err
	}

	return db, nil
}

// Brings across a songs.db left in the working directory by an older version, but
// only when the library has no database of its own.
//
// Copies rather than moves, so a migration that goes wrong can be undone.
func adoptLegacyDB(dst string) {
	if _, err := os.Stat(dst); err == nil {
		return // not a first run, so the old one has nothing to teach us
	}

	const legacy = "songs.db"
	data, err := os.ReadFile(legacy)
	if err != nil {
		return // nothing there to adopt, which is the normal case
	}

	if err := os.WriteFile(dst, data, 0o644); err != nil {
		log.Printf("move old database: %v", err)
		return
	}
	log.Printf("copied the old database from %s to %s", legacy, dst)
}

// The cover image for a YouTube video, or "" when there is no id to build one
// from. Nothing is fetched here and nothing is stored.
func thumbnailURL(id string) string {
	if id == "" {
		return ""
	}
	return "https://i.ytimg.com/vi/" + id + "/hqdefault.jpg"
}

// The sharper thumbnail addresses, best first. A video does not always have the
// bigger one, so a missing address falls through to the next.
func thumbnailURLs(id string) []string {
	if id == "" {
		return nil
	}
	base := "https://i.ytimg.com/vi/" + id + "/"
	return []string{base + "sddefault.jpg", base + "hqdefault.jpg"}
}

// Records a track in the history, called after it has played rather than before,
// so the history shows what was listened to rather than what was queued. A
// failure is logged and nothing more.
func logSong(db *sql.DB, t Track) {
	if _, err := db.Exec(
		"INSERT INTO songs (id,name,url,title,artist,album,song,genres,duration) VALUES (?,?,?,?,?,?,?,?,?)",
		t.ID,
		t.Filename,
		t.PageURL,
		t.Title,
		t.Artist,
		t.Album,
		t.Song,
		t.genreString(),
		t.Duration.Milliseconds(),
	); err != nil {
		log.Printf("log song %s: %v", t.label(), err)
	}
}

// A downloaded mp3's filename turned into something worth showing a human, with
// the video id and the "youtube - " prefix stripped off.
func titleFromFilename(filename string) string {
	title := strings.TrimSuffix(filepath.Base(filename), filepath.Ext(filename))
	if id := parseID(filename); id != "" {
		title = strings.TrimSpace(strings.TrimPrefix(title, id))
	}
	return strings.TrimSpace(strings.TrimPrefix(title, "youtube - "))
}

// Looks a name up on YouTube and returns the top few results.
//
// Only goes to YouTube when there is no recent answer to reuse. When YouTube
// refuses, an older answer is used in place of an error.
func searchYouTube(db *sql.DB, query string) ([]video, error) {
	if remembered, fresh := cachedSearch(db, query); fresh {
		return remembered, nil
	}

	// yt-dlp might not be installed yet, and installing it takes a while, so this
	// happens before the search rather than being the user's problem
	ytdlp.MustInstall(context.TODO(), nil)

	const limit = 3

	// spaced out here rather than inside yt-dlp, to space out whole searches
	youtubeLimiter.wait()

	found, _, err := ytdlp.New().
		Retries("3").
		FlatPlaylist().
		ExtractInfo(context.TODO(), fmt.Sprintf("ytsearch%d:%s", limit, query))
	if err != nil {
		// YouTube is saying no. Something remembered beats an error.
		if remembered, ok := cachedSearch(db, query); ok && len(remembered) > 0 {
			return remembered, nil
		}
		return nil, err
	}

	videos := []video{}
	for _, v := range found {
		if v == nil || v.ID == "" {
			continue
		}
		title := v.ID
		if v.Title != nil {
			title = *v.Title
		}
		videos = append(videos, video{ID: v.ID, Title: title})
		if len(videos) == limit {
			break
		}
	}

	storeSearch(db, query, videos)
	pruneSearchCache(db)

	return videos, nil
}

// Saves one YouTube video as an mp3 in the library and returns the track to play.
// Like searchYouTube this is slow, so it is a cmd.
func downloadVideo(id, title string) (Track, error) {
	ytdlp.MustInstall(context.TODO(), nil)

	pageURL := "https://www.youtube.com/watch?v=" + id

	dir, err := musicDir()
	if err != nil {
		return Track{}, err
	}

	youtubeLimiter.wait()

	res, err := ytdlp.New().
		Retries("3").
		// the embedded client, because the default web client gets the bot check
		SetWorkDir(dir).
		// the tags go into the file, so the music carries its own details with it
		// and other programs can read them
		EmbedMetadata().
		ExtractAudio().
		AudioFormat("mp3").
		Output("%(id)s %(extractor)s - %(title)s.%(ext)s").
		Print("after_move:filepath").
		Run(context.TODO(), pageURL)
	if err != nil {
		return Track{}, err
	}

	filename := lastNonEmptyLine(res.Stdout)
	if filename == "" {
		return Track{}, fmt.Errorf("could not work out where the download went")
	}

	// The bare name, not the path yt-dlp printed: the library can move, the name
	// cannot.
	track := Track{ID: id, Title: title, Filename: filepath.Base(filename)}
	track.fillFromTitle()
	return track, nil
}

// One YouTube search result.
type video struct {
	ID    string
	Title string
}

// The mp3s in the library folder, as tracks ready to play. The title is worked out
// from the filename, because a downloaded file carries the real title in its name.
func localFiles() ([]Track, error) {
	dir, err := musicDir()
	if err != nil {
		return nil, err
	}

	names, err := filepath.Glob(filepath.Join(dir, "*.mp3"))
	if err != nil {
		return nil, err
	}

	tracks := []Track{}
	for _, name := range names {
		// just the file name, not the whole path: a path in the database breaks if
		// the library ever moves.
		base := filepath.Base(name)
		track := Track{
			ID:       parseID(base),
			Title:    titleFromFilename(base),
			Filename: base,
		}
		// The artist is usually only in the title, and the title is all a local
		// file has.
		track.fillFromTitle()
		tracks = append(tracks, track)
	}

	return tracks, nil
}

// One row of the songs table, carrying enough to play it again.
type songRow struct {
	Seq   int64
	Track Track
}

const songColumns = `seq,id,name,url,title,artist,album,song,genres,duration`

func scanSong(rows interface{ Scan(...any) error }) (songRow, error) {
	var (
		row                       songRow
		id, name                  sql.NullString
		url, title, artist, album sql.NullString
		song                      sql.NullString
		genres                    sql.NullString
		duration                  sql.NullInt64
	)
	// Every column is nullable in sqlite's eyes, so they are all read as nullable.
	err := rows.Scan(&row.Seq, &id, &name, &url, &title, &artist, &album, &song, &genres, &duration)
	if err != nil {
		return songRow{}, err
	}
	row.Track.ID = id.String
	row.Track.Filename = name.String
	row.Track.PageURL = url.String
	row.Track.Stream = row.Track.PageURL != ""
	row.Track.Title = title.String
	if row.Track.Title == "" {
		row.Track.Title = titleFromFilename(row.Track.Filename)
	}
	row.Track.Artist = artist.String
	row.Track.Album = album.String
	row.Track.Song = song.String
	if genres.String != "" {
		row.Track.Genres = strings.Split(genres.String, ",")
	}
	row.Track.Duration = time.Duration(duration.Int64) * time.Millisecond
	return row, nil
}

// Every song that has been played, newest first.
func historyTracks(db *sql.DB) ([]Track, error) {
	rows, err := db.Query(`SELECT ` + songColumns + ` FROM songs ORDER BY seq DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tracks := []Track{}
	for rows.Next() {
		row, err := scanSong(rows)
		if err != nil {
			log.Printf("history: %v", err)
			continue
		}
		tracks = append(tracks, row.Track)
	}
	return tracks, rows.Err()
}

// The YouTube video id out of a downloaded filename, which yt-dlp writes as
// "<id> <extractor> - <title>.<ext>". "" when the first field is not shaped like an
// id, which is how a hand named mp3 is recognised as having nothing to recover.
func parseID(filename string) string {
	fields := strings.Fields(filepath.Base(strings.TrimSpace(filename)))
	if len(fields) == 0 {
		return ""
	}

	id := fields[0]
	if len(id) != 11 {
		return ""
	}

	for _, char := range id {
		if (char < 'a' || char > 'z') &&
			(char < 'A' || char > 'Z') &&
			(char < '0' || char > '9') &&
			char != '_' && char != '-' {
			return ""
		}
	}

	return id
}

// The final non empty line of s with its whitespace trimmed: yt-dlp reports the
// file it wrote as the last non empty line of its output.
func lastNonEmptyLine(s string) string {
	var last string
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			last = line
		}
	}
	return last
}

// ==================== player_mpv.go ====================

// What the display is allowed to ask of the player. Exists so the tick can be
// tested without a sound device.
type audio interface {
	// Point the player at something, paused.
	Start(input string) error

	// What a key press reaches for.
	Play()
	Pause()
	SetVolume(float64)

	// Move playback by a delta.
	SeekBy(time.Duration)

	// Whether the track is still going, and why it stopped. Err is nil for a track
	// that reached its end, which separates a song in the history from a failure.
	Playing() bool
	Err() error

	// For the progress bar. Length is 0 when nothing could say, which the display
	// treats as a bar counting up with no total rather than as a failure.
	Position() time.Duration
	Length() time.Duration

	// Ends the current track but keeps the player for the next one.
	Stop()

	// Only for the end of the program.
	Close()
}

// The audio: a wrapper around libmpv, which opens the sound device itself, decodes
// whatever it is pointed at, and seeks without being restarted.
//
// One player for the whole session rather than one per track: the audio device is
// slow to open and mpv is built to keep it open, so a new track is a loadfile onto
// the same instance with no gap of silence between two of them.
type player struct {
	handle *mpv.Mpv

	// Guards everything below. The event loop writes these from mpv's own
	// goroutine and the display reads them from the one running Update.
	mu sync.Mutex

	// True once the track has run out or broken. The display watches this to know
	// when to move on, which is why it is here rather than read back off mpv's
	// pause flag: pause is also true while mpv opens the audio device, and reading
	// that as a finished track would skip every stream.
	ended bool

	// What went wrong, if anything.
	err error

	// Where a seek was asked to go, held until mpv's own position catches up, so
	// the bar does not jump to the wrong place and then correct itself.
	seekTarget time.Duration

	// When seekTarget stops being believable. A seek on a slow file can take
	// longer than this, and past it the display falls back to what mpv says.
	seekUntil time.Time

	// shutting tells the event loop to stop, stopped is closed by that loop on its
	// way out. They exist so Close can take the handle apart only once nothing is
	// reading it.
	shutting chan struct{}
	stopped  chan struct{}

	// Keeps Close from running twice: destroying an already destroyed handle is a
	// crash, and the defers that call it can easily both run.
	closeOnce sync.Once
}

// The one player this program will ever have.
func newPlayer() (audio, error) {
	handle := mpv.New()
	if handle == nil {
		return nil, fmt.Errorf("could not create an mpv instance")
	}

	// vo=null because there is no video and the interface draws itself in a
	// terminal. The audio filter graph is left alone: mpv already matches the
	// sample rate to the device.
	//
	// terminal=no because mpv would otherwise print its own status lines over the
	// interface and claim the keys this program listens for.
	settings := [][2]string{
		{"vo", "null"},
		{"terminal", "no"},
		{"audio-display", "no"},
		{"idle", "yes"},
		// Enough room to ride out a slow moment without dropping out, and small
		// enough that seeking back is not replaying megabytes of already-decoded
		// audio.
		{"demuxer-max-bytes", "32MiB"},
		{"cache-secs", "30"},
	}
	for _, setting := range settings {
		if err := handle.SetOptionString(setting[0], setting[1]); err != nil {
			handle.Destroy()
			return nil, fmt.Errorf("mpv option %q: %w", setting[0], err)
		}
	}

	if err := handle.Initialize(); err != nil {
		handle.Destroy()
		return nil, fmt.Errorf("mpv: %w", err)
	}

	p := &player{
		handle:   handle,
		shutting: make(chan struct{}),
		stopped:  make(chan struct{}),
	}

	go p.listen()

	return p, nil
}

// mpv's event loop: runs for the life of the program and takes in the two events
// worth acting on, a file loaded and a file ended.
//
// It updates the player's own fields rather than passing anything along. The
// mutex is the whole of the hand-off: nothing here touches the display, and the
// end of a track is never dropped, because losing that leaves the queue stuck.
func (p *player) listen() {
	// closed on the way out, so Close knows the handle is no longer being touched
	// before it destroys it
	defer close(p.stopped)

	for {
		// -1 means wait here until mpv has an event. Zero would mean "do not wait",
		// so this loop would spin as fast as the CPU allows and eat a whole core
		// while nothing plays. Close calls Wakeup to break us out of this wait.
		event := p.handle.WaitEvent(-1)

		// the loop is about to end rather than the next event, which is how the
		// empty one Wakeup sends is told apart
		select {
		case <-p.shutting:
			return
		default:
		}

		switch event.EventID {
		case mpv.EventFileLoaded:
			// the audio is really going now, so a promised seek is either done
			// or never going to happen
			p.mu.Lock()
			p.seekTarget = 0
			p.seekUntil = time.Time{}
			p.mu.Unlock()
		case mpv.EventEnd:
			end := event.EndFile()
			// A track that played out reports EOF, one that failed reports ERROR.
			// Stopping one ourselves reports STOP, and that has to be ignored: Stop
			// is called on every track change and the event arrives afterwards, so
			// treating it as an end would mark the next track finished before it
			// had played a note.
			p.mu.Lock()
			switch end.Reason {
			case mpv.EndFileEOF:
				p.ended = true
			case mpv.EndFileError:
				p.ended = true
				p.err = end.Error
			}
			p.mu.Unlock()
		}
	}
}

// Points mpv at something and leaves it paused, so the caller decides when sound
// starts.
//
// Arriving paused is the point. Resolving a stream is a second of network on its
// own goroutine, and someone who picks a track then presses p to get on with
// something else should not be interrupted by the audio of the track they already
// moved past.
//
// The pause is set before the loadfile, not after: mpv's default is to play what
// it loads, so a loadfile onto an unpaused instance starts coming out of the
// speakers before Start has even returned.
func (p *player) Start(input string) error {
	p.mu.Lock()
	p.ended = false
	p.err = nil
	p.seekTarget = 0
	p.seekUntil = time.Time{}
	p.mu.Unlock()

	_ = p.handle.SetProperty("pause", mpv.FormatFlag, true)

	if err := p.handle.Command([]string{"loadfile", input, "replace"}); err != nil {
		p.setBroken(err)
		return err
	}
	return nil
}

func (p *player) setBroken(err error) {
	p.mu.Lock()
	p.ended = true
	p.err = err
	p.mu.Unlock()
}

func (p *player) Play() {
	_ = p.handle.SetProperty("pause", mpv.FormatFlag, false)
}

func (p *player) Pause() {
	_ = p.handle.SetProperty("pause", mpv.FormatFlag, true)
}

// Whether this track is still going. The display combines it with its own paused
// flag, so this is the other half.
func (p *player) Playing() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.ended
}

// What went wrong, or nil for a track that finished or is still going.
func (p *player) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// How far into the track playback is, which mpv knows because it is the one doing
// the playing.
func (p *player) Position() time.Duration {
	p.mu.Lock()
	target, until := p.seekTarget, p.seekUntil
	p.mu.Unlock()

	// a seek that has not landed yet is promised as the place it is going
	if !until.IsZero() && time.Now().Before(until) {
		return target
	}

	seconds, err := p.getFloat("time-pos")
	if err != nil || seconds < 0 {
		return 0
	}
	return time.Duration(seconds * float64(time.Second))
}

// How long the whole track is, or 0 when nothing could say. A stream can take a
// moment to work this out, so the display treats 0 as a bar with no total.
func (p *player) Length() time.Duration {
	seconds, err := p.getFloat("duration")
	if err != nil || seconds <= 0 {
		return 0
	}
	return time.Duration(seconds * float64(time.Second))
}

func (p *player) getFloat(property string) (float64, error) {
	value, err := p.handle.GetProperty(property, mpv.FormatDouble)
	if err != nil {
		return 0, err
	}
	number, ok := value.(float64)
	if !ok {
		return 0, fmt.Errorf("mpv property %q was not a number", property)
	}
	return number, nil
}

// Moves playback by delta and promises the display the place it is going, so the
// bar does not read the old position for a moment after the key.
func (p *player) SeekBy(delta time.Duration) {
	// where we are now, read before the lock is taken: a sync.Mutex is not
	// reentrant, so asking for it while holding the lock is a deadlock
	current := p.Position()

	_ = p.handle.Command([]string{"seek", seconds(delta), "relative"})

	// mpv clamps a seek past either end itself, so the promise is only a guess
	p.mu.Lock()
	p.seekTarget = current + delta
	p.seekUntil = time.Now().Add(2 * time.Second)
	p.mu.Unlock()
}

// The model's 0 to 1, handed to mpv as its 0 to 100. Nothing is kept here: the
// model owns the number.
func (p *player) SetVolume(volume float64) {
	_ = p.handle.SetProperty("volume", mpv.FormatDouble, volume*100)
}

// Ends whatever is playing but keeps the instance, and the open audio device, for
// the next track.
func (p *player) Stop() {
	p.mu.Lock()
	p.ended = true
	p.seekTarget = 0
	p.seekUntil = time.Time{}
	p.mu.Unlock()

	_ = p.handle.Command([]string{"stop"})
}

// Tears the instance down for good. Only for the end of the program: Stop is what a
// track change uses.
//
// The order is not negotiable. Destroying an mpv handle frees the memory the event
// loop is parked in, so the loop has to be on its way out first, and WaitEvent has
// to be nudged to notice that. The other way round is a crash or a hang.
func (p *player) Close() {
	p.closeOnce.Do(func() {
		close(p.shutting)
		// unblocks the WaitEvent in listen, which then sees shutting and returns
		p.handle.Wakeup()
		<-p.stopped
		p.handle.Destroy()
	})
}

// A duration the way mpv's seek command wants it, as a number of seconds.
func seconds(d time.Duration) string {
	return fmt.Sprintf("%.3f", d.Seconds())
}

// Points the player at a track and leaves it paused, ready for the caller to
// start.
//
// Gives back the track with whatever was learned on the way: for a stream that
// is what yt-dlp knows, and for a local file it is what the title says.
func openTrack(a audio, t Track) (Track, error) {
	if t.Stream {
		url, meta, err := streamURL(t.PageURL)
		if err != nil {
			return t, err
		}
		t.apply(meta)
		t.fillFromTitle()
		return t, a.Start(url)
	}

	t.fillFromTitle()
	path, err := musicPath(t.Filename)
	if err != nil {
		return t, err
	}
	return t, a.Start(path)
}

// Asks yt-dlp to work out a direct link to the audio of a YouTube video, without
// downloading any of it.
//
// The url is the only thing that has to be resolved, because mpv does the rest. A
// url expires eventually, but a direct media link is good for hours and a track is
// minutes, so it outlasts the playing.
//
// The metadata comes back with it, because it has already been fetched and
// throwing it away would mean asking again later.
func streamURL(pageURL string) (string, trackMeta, error) {
	if pageURL == "" {
		return "", trackMeta{}, fmt.Errorf("this track has no url to play from")
	}

	// yt-dlp might not be installed yet, and installing it takes a while, so this
	// happens up front rather than being the user's problem mid-track
	ytdlp.MustInstall(context.TODO(), nil)

	// a stream spends from the same budget as a search, so switching to stream
	// mode is not a way round the limiter
	youtubeLimiter.wait()

	found, _, err := ytdlp.New().
		Retries("3").
		// web_embedded rather than the default web client: YouTube answers the
		// default client with "Sign in to confirm you're not a bot" once it has
		// decided an address is a bot.
		// bestaudio, asked for by name, which is what puts the resolved url in the
		// top-level url field.
		Format("bestaudio").
		ExtractInfo(context.TODO(), pageURL)
	if err != nil {
		return "", trackMeta{}, fmt.Errorf("could not resolve a stream for %s: %w", pageURL, err)
	}
	if len(found) == 0 || found[0] == nil {
		return "", trackMeta{}, fmt.Errorf("yt-dlp found nothing at %s", pageURL)
	}

	info := found[0]
	if info.URL == nil || *info.URL == "" {
		return "", trackMeta{}, fmt.Errorf("yt-dlp gave no playable url for %s", pageURL)
	}

	// A freshly resolved url answers 403 for the first second or two of its life,
	// which is YouTube letting the address settle. Handing the url straight to
	// mpv means a refusal, and a refusal is silent from mpv's side: the position
	// simply never moves, which looks like a broken sound card.
	time.Sleep(3 * time.Second)

	meta := metaFromInfo(info)
	if meta.Artist == "" {
		// The channel is the artist for an official upload, and the auto-generated
		// music channels are named "Artist - Topic".
		meta.Artist = artistFromUploader(derefString(info.Uploader))
	}

	return *info.URL, meta, nil
}

// The string a pointer is holding, or "" when there is none.
func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ==================== playlist.go ====================

type Playlist struct {
	ID          int
	Name        string
	Description string
	CreatedAt   time.Time
	// will add more later , these should be fine for now
}

func createPlaylist(db *sql.DB, name, description string) (int64, error) {
	res, err := db.Exec(`INSERT INTO playlists (name,description) VALUES(?, ?)`, name, description)
	if err != nil {
		return 0, err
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
	_, err := db.Exec(`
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
	if err != nil {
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

// ==================== metadata.go ====================

// The music's own details: who made it, what it is on, what it sounds like, and
// how long it runs.
//
// Where they come from varies. yt-dlp knows the artist, the album and the song
// for most videos, from YouTube's own metadata. For the rest the artist is in
// the title, because most official uploads are titled "Artist - Song (Official
// Video)".
// The words in a title that mean the video is not the song: official video, 4K,
// remastered and the rest. None of them are ever part of an artist's name.
//
// "video", "audio" and "hd" are left out on purpose: they turn up inside real
// band names, and a title that says "Official Video" has already been caught by
// "official".
var titleNoise = regexp.MustCompile(`(?i)\b(official|music video|lyric video|lyrics|visuali[sz]er|remaster(ed)?|4k|full album|explicit)\b`)

// The same words in brackets, which is how they usually arrive.
var titleNoiseInBrackets = regexp.MustCompile(`(?i)\s*[\(\[][^()\[\]]*\b(official|music video|lyric|visuali[sz]er|remaster(ed)?|4k|full album|explicit|hd|hq|audio|video)\b[^()\[\]]*[\)\]]`)

// The separators a title puts between the artist and the song.
var titleSeparators = []string{" - ", " – ", " — "}

// Splits a title into the artist and the song, when the title says.
//
// Most official uploads are titled "Artist - Song (Official Video)", and for
// those the artist is in the title and nowhere else.
func splitTitle(title string) (artist, song string) {
	title = strings.TrimSpace(title)

	// With no separator the whole title is the song.
	song = title

	for _, sep := range titleSeparators {
		i := strings.Index(title, sep)
		if i <= 0 {
			continue
		}
		artist = strings.TrimSpace(title[:i])
		song = strings.TrimSpace(title[i+len(sep):])
		if titleNoise.MatchString(artist) {
			return "", ""
		}
		break
	}

	// The words that are not the song: official video, 4K, remastered.
	return artist, strings.TrimSpace(titleNoiseInBrackets.ReplaceAllString(song, ""))
}

// The artist out of a title, when the title says.
func artistFromTitle(title string) string {
	artist, _ := splitTitle(title)
	return artist
}

// The artist out of the channel a video came from.
//
// The auto-generated music channels are named "Artist - Topic", so the suffix
// comes off, and what is left is the artist.
func artistFromUploader(uploader string) string {
	uploader = strings.TrimSpace(uploader)
	for _, suffix := range []string{" - Topic", " - topic", " - VEVO", " - vevo"} {
		uploader = strings.TrimSuffix(uploader, suffix)
	}
	return strings.TrimSpace(uploader)
}

// The music's own details, as far as they are known.
type trackMeta struct {
	Artist   string
	Album    string
	Song     string
	Genres   []string
	Duration time.Duration
}

// What yt-dlp knows about a track.
//
// The genres are only there for the videos that carry a MusicBrainz block, so
// they are usually empty. The artist, the album and the song come from
// YouTube's own metadata and are usually there.
func metaFromInfo(info *ytdlp.ExtractedInfo) trackMeta {
	var m trackMeta
	if info == nil {
		return m
	}

	if len(info.Artists) > 0 {
		m.Artist = info.Artists[0]
	}
	if info.Album != nil {
		m.Album = *info.Album
	}
	if info.Track != nil {
		m.Song = *info.Track
	}
	m.Genres = info.Genres
	if info.Duration != nil && *info.Duration > 0 {
		m.Duration = time.Duration(*info.Duration * float64(time.Second))
	}

	return m
}

// Puts the metadata on a track, keeping whatever the track already knew.
func (t *Track) apply(m trackMeta) {
	if m.Artist != "" {
		t.Artist = m.Artist
	}
	if m.Album != "" {
		t.Album = m.Album
	}
	if m.Song != "" {
		t.Song = m.Song
	}
	if len(m.Genres) > 0 {
		t.Genres = m.Genres
	}
	if m.Duration > 0 {
		t.Duration = m.Duration
	}
}

// Fills in what the title knows, when nothing else said.
//
// The title is the last place looked, because it is the least reliable: it says
// "Artist - Song (Official Video)" and nothing else.
func (t *Track) fillFromTitle() {
	artist, song := splitTitle(t.Title)

	if t.Artist == "" {
		t.Artist = artist
	}
	if t.Song == "" {
		t.Song = song
	}
}

// The genre list as one string, for the database.
func (t Track) genreString() string {
	return strings.Join(t.Genres, ",")
}

// The name of the song, which is the video title when nothing said otherwise.
func (t Track) name() string {
	if t.Song != "" {
		return t.Song
	}
	return t.Title
}

// ==================== musicbrainz.go ====================

var (
	musicbrainzBaseURL = "https://musicbrainz.org"
	musicbrainzClient  = &http.Client{Timeout: 15 * time.Second}
)

const musicbrainzUserAgent = "ektara (https://github.com/korrykatti/ektara)"

// dont spam , blocks last hours
var musicbrainzLimiter = newBurstLimiter(1, time.Second)

// cache key prefix
const genreCachePrefix = "genre:"

// -- JSON shapes --
type mbArtist struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type mbArtistCredit struct {
	// name as credited on this recording
	Name   string   `json:"name"`
	Artist mbArtist `json:"artist"`
}

type mbReleaseGroup struct {
	ID             string   `json:"id"`
	PrimaryType    string   `json:"primary-type"`
	SecondaryTypes []string `json:"secondary-types"`
}

type mbRelease struct {
	ReleaseGroup mbReleaseGroup `json:"release-group"`
}

type mbRecording struct {
	ID           string           `json:"id"`
	Title        string           `json:"title"`
	Length       int              `json:"length"` // in ms
	Video        bool             `json:"video"`  // idek why this , but musicBrainz has it
	ArtistCredit []mbArtistCredit `json:"artist-credit"`
	Releases     []mbRelease      `json:"releases"`
}

type mbGenre struct {
	Name string `json:"name"`
	// how strongly music brainz associates this genere with entity
	// for oredering not confidence
	Count int `json:"count"`
}

// Both /release-group/<mbid> and /artist/<mbid> with inc=genres answer with this shape
type mbGenreAnswer struct {
	Genres []mbGenre `json:"genres"`
}

// -- json shapes helpers --

// Combines all credited names into one string to support multi-artist matching
func (r mbRecording) credit() string {
	names := make([]string, 0, len(r.ArtistCredit))
	for _, c := range r.ArtistCredit {
		names = append(names, c.Name)
	}
	return strings.Join(names, ", ")
}

// Uses the first credited artist when the release has no genres
func (r mbRecording) primaryArtistID() string {
	if len(r.ArtistCredit) == 0 {
		return ""
	}
	return r.ArtistCredit[0].Artist.ID
}

// Lowercases and trims titles for exact matching, so "Song" won't match "Song (Live)"
func normaliseTitle(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// Matches by title and artist first; uses duration only to choose between valid matches
func pickRecording(records []mbRecording, song, artist string, duration time.Duration) (mbRecording, bool) {
	want := normaliseTitle(song)
	who := strings.ToLower(strings.TrimSpace(artist))
	if want == "" || who == "" {
		return mbRecording{}, false
	}
	var (
		best      mbRecording
		found     bool
		bestDelta time.Duration
	)

	for _, r := range records {
		if r.Video {
			continue // concert recording or MV
		}
		if normaliseTitle(r.Title) != want {
			continue // isn't it normalize not normalise
		}
		// Matches the artist name even when credits include extra names or use shorter names
		credit := strings.ToLower(r.credit())
		if credit == "" {
			continue
		}
		if !strings.Contains(credit, who) && !strings.Contains(who, credit) {
			continue
		}
		// how feasible may it be to self host musicbrainz ?
		delta := time.Duration(0)
		if duration > 0 && r.Length > 0 {
			delta = duration - time.Duration(r.Length)*time.Millisecond
			if delta < 0 {
				delta = -delta
			}
		}
		// first match win default ; later match take over if more length closer
		if !found || (r.Length > 0 && delta < bestDelta) {
			best, found, bestDelta = r, true, delta
		}
	}
	return best, found
}

// Prefers albums, EPs, and singles because compilations and DJ mixes often have mixed genres
func (rg mbReleaseGroup) preferred() bool {
	switch strings.ToLower(rg.PrimaryType) {
	case "album", "ep", "single":
	default:
		return false
	}
	for _, secondary := range rg.SecondaryTypes {
		switch strings.ToLower(secondary) {
		case "compilation", "dj-mix":
			return false
		}
	}
	return true
}

// Prefers a suitable album, EP, or single, otherwise uses the first available release group
func pickReleaseGroup(r mbRecording) (string, bool) {
	fallback := ""
	for _, release := range r.Releases {
		id := release.ReleaseGroup.ID
		if id == "" {
			continue
		}
		if fallback == "" {
			fallback = id
		}
		if release.ReleaseGroup.preferred() {
			return id, true
		}
	}
	return fallback, fallback != ""
}

// --- merging the genres ---
// Combines genres, removes case-insensitive duplicates, and keeps the top three by count, breaking ties alphabetically
func mergeGenres(groups ...[]mbGenre) []string {
	counts := map[string]int{}
	names := map[string]string{}

	for _, group := range groups {
		for _, genre := range group {
			name := strings.TrimSpace(genre.Name)
			if name == "" {
				continue
			}
			key := strings.ToLower(name)
			counts[key] += genre.Count
			if _, seen := names[key]; !seen {
				names[key] = name
			}
		}
	}
	keys := make([]string, 0, len(counts))
	// i hope you leave
	for key := range counts {
		keys = append(keys, key)
		// and don't come back
	}
	sort.Slice(keys, func(i, j int) bool {
		if counts[keys[i]] != counts[keys[j]] {
			return counts[keys[i]] > counts[keys[j]]
		}
		return keys[i] < keys[j]
	})
	genres := make([]string, 0, 3)
	for _, key := range keys {
		genres = append(genres, names[key])
		if len(genres) == 3 {
			break
		}
	}
	return genres
}

// musicBrainz talking

func musicbrainzGet(ctx context.Context, path string, out any) error {
	const attempts = 3
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		musicbrainzLimiter.wait()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, musicbrainzBaseURL+path, nil)
		if err != nil {
			return err
		}
		req.Header.Set("User-Agent", musicbrainzUserAgent)
		req.Header.Set("Accept", "application/json")

		resp, err := musicbrainzClient.Do(req)
		if err != nil {
			// connection failure != refusal to answer
			return err
		}
		if resp.StatusCode == http.StatusServiceUnavailable {
			resp.Body.Close()
			lastErr = fmt.Errorf("Musicbrainz: %s", resp.Status)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return fmt.Errorf("Musicbrainz: %s for %s", resp.Status, path)
		}
		err = json.NewDecoder(resp.Body).Decode(out)
		resp.Body.Close()
		if err != nil {
			return err
		}
		return nil
	}
	return lastErr
}

// quoteLucene wraps a term in quotes. Titles contain "+", ":", "-" and other
// characters Lucene treats as operators; quoting makes them words again.
func quoteLucene(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

// asks for five most likely recordings for this song and artist
func searchRecordings(ctx context.Context, song, artist string) ([]mbRecording, error) {
	query := "recording:" + quoteLucene(song) // i have no idea how or what lucene does whatever it does , it was just suggested to me
	if artist != "" {
		query += "  AND artist:" + quoteLucene(artist)
	}
	path := "/ws/2/recording?" + url.Values{
		"query": {query},
		"fmt":   {"json"},
		"limit": {"5"},
	}.Encode()

	var answer struct {
		Recordings []mbRecording `json:"recordings"`
	}
	if err := musicbrainzGet(ctx, path, &answer); err != nil {
		return nil, err
	}
	return answer.Recordings, nil
}

func releaseGroupGenres(ctx context.Context, id string) ([]mbGenre, error) {
	var answer mbGenreAnswer
	path := "/ws/2/release-group/" + /* walking out the door with your bags */ url.PathEscape(id) + "?inc=genres&fmt=json"
	if err := musicbrainzGet(ctx, path, &answer); err != nil {
		return nil, err
	}
	return answer.Genres, nil
}

func artistGenres(ctx context.Context, id string) ([]mbGenre, error) {
	var answer mbGenreAnswer
	path := "/ws/2/artist/" + url.PathEscape(id) + "?inc=genres&fmt=json"
	if err := musicbrainzGet(ctx, path, &answer); err != nil {
		return nil, err
	}
	return answer.Genres, nil
}

// --- resolver ---
// returns the genres for a song or an error if the lookup fails
func findGenres(ctx context.Context, db *sql.DB, t Track) ([]string, error) {
	key := lyricsKey(t)
	if cached, ok := cachedGenres(db, key); ok {
		return cached, nil
	}
	q := lyricQueryFromTrack(t)
	// yt-dlp sometimes puts "(Remastered 2009)" or "(Official Audio)" in the
	// song name. That is title noise, not part of the title, and MusicBrainz
	// does not file it that way; the rest of the program already strips it.
	q.Song = strings.TrimSpace(titleNoiseInBrackets.ReplaceAllString(q.Song, ""))
	if q.Song == "" || q.Artist == "" {
		return nil, nil
	}
	records, err := searchRecordings(ctx, q.Song, q.Artist)
	if err != nil {
		return nil, err
	}

	rec, ok := pickRecording(records, q.Song, q.Artist, q.Duration)
	if !ok {
		// song not in musicbrainz so cache and save it
		storeGenres(db, t, nil)
		return nil, nil
	}

	var groups [][]mbGenre
	if rg, ok := pickReleaseGroup(rec); ok {
		genres, err := releaseGroupGenres(ctx, rg)
		if err != nil {
			return nil, err
		}
		groups = append(groups, genres)
	}
	// Uses artist genres only when release group genres are unavailabl
	if len(groups) == 0 || len(groups[0]) == 0 {
		if id := rec.primaryArtistID(); id != "" {
			genres, err := artistGenres(ctx, id)
			if err != nil {
				return nil, err
			}
			groups = append(groups, genres)
		}
	}
	found := mergeGenres(groups...)
	storeGenres(db, t, found)
	return found, nil
}

// --- cache ---

// cachedGenres returns cached genres and indicates whether a lookup was performed
func cachedGenres(db *sql.DB, trackKey string) ([]string, bool) {
	if db == nil || trackKey == "|" {
		return nil, false
	}
	var payload string
	err := db.QueryRow(
		"SELECT results FROM search_cache WHERE query = ?",
		genreCachePrefix+trackKey,
	).Scan(&payload)
	// man my back hurts so bad rn
	if err != nil {
		return nil, false
	}

	var genres []string
	if err := json.Unmarshal([]byte(payload), &genres); err != nil {
		return nil, false
	}
	return genres, true
}

// i think the issue with current times that our work and fun both are behind the screen
// so u think u are getting a rest but no
// more outside is needed
// i think i will go play tmrw
// wont commit this today
// will commit when done
// man

// caches the genres, logging any storage errors
func storeGenres(db *sql.DB, t Track, genres []string) {
	key := lyricsKey(t)
	// good morning , the pain is still there
	if db == nil || key == "|" {
		return
	}
	// i woke up an hour earlire today
	if genres == nil {
		// Ensure empty genres are stored as [] instead of null
		genres = []string{}
	}
	// screens shoulnt be the firs thign in the mornign
	payload, err := json.Marshal(genres)
	// ofc apart from alarm
	if err != nil {
		log.Printf("cache genres %s: %v", t.label(), err)
		return
	}
	// i thikn i should start by going out for running in the morining
	// even walking is fine
	_, err = db.Exec(`
	INSERT INTO search_cache (query, results, fetched_at) VALUES (?,?,?)
	ON CONFLICT(query) DO UPDATE SET
		results = excluded.results,
		fetched_at = excluded.fetched_at
	`,
		genreCachePrefix+key, string(payload), time.Now().Unix(),
	)
	if err != nil {
		log.Printf("cache grens %s: %v", t.label(), err)
	}
	// i hope the tea is good today

}

// ==================== lyrics.go ====================

// Where the words of a song come from, and when they are sung.
//
// The words come from https://lrclib.net, a free and open lyrics database. No
// key and no registration. Two things happen here: the words are looked up over
// the network, and the timestamps inside them are read out, so they can follow
// the music later.
// The address the lyrics are fetched from, and the client that does the
// fetching. Vars rather than consts so the tests can point both at a local
// server, which is how the client is tested without any network.
var (
	lyricsBaseURL = "https://lrclib.net"
	lyricsClient  = &http.Client{Timeout: 15 * time.Second}
)

// A contact address, so they know who to find if something goes wrong. It is
// not enforced, but it is how lrclib.net asks to be used.
const lyricsUserAgent = "ektara (https://github.com/korrykatti/ektara)"

// One request at a time, with a pause between the end of one and the start of
// the next, which is what lrclib.net's usage note asks for. Its own limiter, not
// YouTube's, so a lyrics lookup never stalls a search and the other way round.
var lyricsLimiter = newBurstLimiter(1, 400*time.Millisecond)

// Store lyrics in the search cache using prefixed keys to avoid conflicts and prevent pruning
const lyricsCachePrefix = "lyrics:"

// One record of the search answer: what LRCLIB says about one version of the
// song. Search is fuzzy, so there are often several, and picking the right one
// is the work below.
type lyricRecord struct {
	ID           int     `json:"id"`
	TrackName    string  `json:"trackName"`
	ArtistName   string  `json:"artistName"`
	AlbumName    string  `json:"albumName"`
	Duration     float64 `json:"duration"`
	Instrumental bool    `json:"instrumental"`
	SyncedLyrics string  `json:"syncedLyrics"`
	PlainLyrics  string  `json:"plainLyrics"`
}

// One line of a song, and when it is sung.
type lyricLine struct {
	Time time.Duration
	Text string
}

// Lyrics for one track: either the timed lines, or the plain block, and the
// knowledge that there are no words at all. Exactly one of the first two is
// filled, and neither is when a track is instrumental.
type lyrics struct {
	Synced       []lyricLine
	Plain        string
	Instrumental bool
}

// Turns a record into the shape the screen wants. Records that carry timings
// keep them; records without fall back to the plain block.
func (r lyricRecord) asLyrics() lyrics {
	if r.Instrumental {
		return lyrics{Instrumental: true}
	}
	if lines := parseLRC(r.SyncedLyrics); len(lines) > 0 {
		return lyrics{Synced: lines}
	}
	return lyrics{Plain: r.PlainLyrics}
}

// What a lookup needs from a track: two fields, and two more that help.
type lyricQuery struct {
	Song     string
	Artist   string
	Duration time.Duration
}

// lyricQueryFromTrack builds the lookup for one track. The song title is the
// search key; the track's own name is what to use if the song name was never
// learned. The album is not sent: LRCLIB's search does not want it, and we
// rarely have it.
func lyricQueryFromTrack(t Track) lyricQuery {
	artist := t.Artist
	if artist == "" {
		artist = t.ArtistHint
	}
	q := lyricQuery{Song: t.Song, Artist: artist, Duration: t.Duration}
	if q.Song == "" {
		q.Song = t.Title
	}
	return q
}

// searchLyrics asks LRCLIB for the versions of a song it knows about. An empty
// slice with no error is a real answer: it means nobody has edited in lyrics
// for that track and there is nothing more to find.
//
// There is no retry here. A failed attempt stays a failed attempt; the caller
// decides whether it is worth trying again.
func searchLyrics(ctx context.Context, q lyricQuery) ([]lyricRecord, error) {
	lyricsLimiter.wait()

	form := url.Values{}
	form.Set("track_name", q.Song)
	if q.Artist != "" {
		form.Set("artist_name", q.Artist)
	}
	// Whole seconds are as precise as LRCLIB knows.
	if q.Duration > 0 {
		form.Set("duration", strconv.Itoa(int(q.Duration.Seconds()+0.5)))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, lyricsBaseURL+"/api/search?"+form.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", lyricsUserAgent)

	resp, err := lyricsClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// Everything that is not a list is a problem, including 503, which the
	// server throws about as often as once in ten. The caller retries; it only
	// matters here that a 503 is not mistaken for "there are no lyrics".
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("lrclib search: %s %s", resp.Status, q.Song)
	}

	var records []lyricRecord
	if err := json.NewDecoder(resp.Body).Decode(&records); err != nil {
		return nil, fmt.Errorf("lrclib search: %w", err)
	}
	return records, nil
}

// findLyrics searches with the artist first, then without when that found no words.
func findLyrics(ctx context.Context, q lyricQuery) (lyricRecord, bool, error) {
	records, err := searchLyrics(ctx, q)
	if err != nil {
		return lyricRecord{}, false, err
	}
	found, ok := pickRecord(records, q.Artist, q.Duration)
	if q.Artist == "" || (ok && !found.Instrumental) {
		return found, ok, nil
	}

	loose := q
	loose.Artist = ""
	records, err = searchLyrics(ctx, loose)
	if err != nil {
		return lyricRecord{}, false, err
	}
	if wider, ok := pickRecord(records, q.Artist, q.Duration); ok {
		return wider, true, nil
	}
	return found, ok, nil
}

// pickRecord picks the candidate to sing along to, or says there is none. Three
// senses in order: the version that runs as long as the track does, the version
// with timings over the version without, and the version by the same artist as
// the track was already known for.
func pickRecord(records []lyricRecord, artist string, duration time.Duration) (lyricRecord, bool) {
	var best lyricRecord
	found, bestArtist := false, false
	for _, r := range records {
		if duration > 0 {
			// LRCLIB's own rule, and the only thing that tells the hundred
			// covers of a famous song apart.
			if outBy := r.Duration - duration.Seconds(); outBy > 2 || outBy < -2 {
				continue
			}
		}
		if !found {
			best, found, bestArtist = r, true, artistMatches(r, artist)
			continue
		}
		if beatsRecord(r, best, artist, bestArtist) {
			best, bestArtist = r, artistMatches(r, artist)
		}
	}
	if !found {
		return lyricRecord{}, false
	}
	return best, true
}

// beatsRecord says whether candidate should take the best-so-far's place.
func beatsRecord(candidate, incumbent lyricRecord, artist string, incumbentArtist bool) bool {
	// Timed lyrics can follow the music. Plain ones cannot, so they lose.
	if candidate.SyncedLyrics != "" && incumbent.SyncedLyrics == "" {
		return true
	}
	if incumbent.SyncedLyrics != "" && candidate.SyncedLyrics == "" {
		return false
	}
	// The same artist as the track was already known for, over anybody else.
	return artistMatches(candidate, artist) && !incumbentArtist
}

// artistMatches is deliberately loose: the search is fuzzy, and spelling and
// credit shorthand vary. Either name sitting inside the other is near enough.
func artistMatches(r lyricRecord, artist string) bool {
	artist, r.ArtistName = strings.ToLower(strings.TrimSpace(artist)), strings.ToLower(strings.TrimSpace(r.ArtistName))
	if artist == "" || r.ArtistName == "" {
		return false
	}
	return strings.Contains(r.ArtistName, artist) || strings.Contains(artist, r.ArtistName)
}

// parseLRC reads an LRC file into its lines. LRC is "[mm:ss.xx] line", the xx
// being hundredths of a second. Tags that carry metadata, like [ti:...], carry
// no time and no words worth showing, so their lines are dropped.
func parseLRC(raw string) []lyricLine {
	var lines []lyricLine
	for _, row := range strings.Split(raw, "\n") {
		row = strings.TrimRight(row, "\r")

		times, text := peelTimestamps(row)
		if len(times) == 0 {
			continue
		}
		// A line with a time and no words is a silence in the song, and a
		// highlight over empty space says nothing. Dropped.
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		for _, t := range times {
			lines = append(lines, lyricLine{Time: t, Text: text})
		}
	}
	// Honest as the file may be about its order, the follow-along presumes the
	// times go up, so they are put in order regardless.
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].Time < lines[j].Time })
	return lines
}

// peelTimestamps takes the bracketed times off the front of one LRC row and
// says what is left. There may be several, which is how the same line is made
// to appear twice. When the bracket is something else, like a [ti:...] tag, the
// row is dropped along with everything in it.
func peelTimestamps(row string) (times []time.Duration, text string) {
	for strings.HasPrefix(row, "[") {
		end := strings.Index(row, "]")
		if end < 0 {
			return times, ""
		}
		at, ok := parseTimestamp(row[1:end])
		if !ok {
			return times, ""
		}
		times = append(times, at)
		row = row[end+1:]
	}
	return times, row
}

// parseTimestamp reads one time of an LRC row: minutes, seconds and a fraction
// of a second. A comma may stand in for the dot, and there may be an hour part.
func parseTimestamp(s string) (time.Duration, bool) {
	s = strings.TrimSpace(s)
	// A comma stands in for the dot in some files.
	s = strings.ReplaceAll(s, ",", ".")

	whole, frac, _ := strings.Cut(s, ".")
	parts := strings.Split(whole, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}

	var n [3]int // hours, minutes, seconds
	for i, p := range parts {
		v, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || v < 0 {
			return 0, false
		}
		n[3-len(parts)+i] = v
	}

	at := time.Duration(n[0])*time.Hour +
		time.Duration(n[1])*time.Minute +
		time.Duration(n[2])*time.Second
	return at + time.Duration(fracSeconds(frac)*float64(time.Second)), true
}

// fracSeconds turns the text after the dot into a part of one second. One digit
// is tenths, two are hundredths, as LRC writes them, and three or more are
// thousandths.
func fracSeconds(frac string) float64 {
	if frac == "" {
		return 0
	}
	v, err := strconv.Atoi(frac)
	if err != nil || v < 0 {
		return 0
	}
	if len(frac) < 3 {
		return float64(v) / float64(pow10(len(frac)))
	}
	return float64(v) / 1000
}

// pow10 is ten to the n, for turning a count of digits into its place value.
func pow10(n int) int {
	v := 1
	for ; n > 0; n-- {
		v *= 10
	}
	return v
}

// Tracks cached lyrics, including empty results; failed lookups are not cached
func cachedLyrics(db *sql.DB, trackID string) (lyrics, bool) {
	// wihtot and id there is no key , and nothing was ever stored
	if trackID == "" {
		return lyrics{}, false
	}

	var payload string
	err := db.QueryRow(
		"SELECT results FROM search_cache WHERE query = ?",
		lyricsCachePrefix+trackID,
	).Scan(&payload)
	if err != nil {
		return lyrics{}, false
	}
	var remembered lyrics
	if err := json.Unmarshal([]byte(payload), &remembered); err != nil {
		return lyrics{}, false
	}
	return remembered, true
}

// Caches track lyrics; cache errors are logged without affecting successful lookups
func storeLyrics(db *sql.DB, t Track, found lyrics) {
	if t.ID == "" {
		return // Manually named files have no ID to use as a key
	}

	payload, err := json.Marshal(found)
	if err != nil {
		log.Printf("cache lyrics %s: %v", t.label(), err)
		return
	}

	_, err = db.Exec(`
	INSERT INTO search_cache (query, results, fetched_at) VALUES (?,?,?)
	ON CONFLICT(query) DO UPDATE SET
		results = excluded.results,
		fetched_at = excluded.fetched_at
	`,
		lyricsCachePrefix+t.ID, string(payload), time.Now().Unix(),
	)
	if err != nil {
		log.Printf("cache lyrics %s: %v", t.label(), err)
	}
}

// Identifies the track by video ID or local file name to reject stale lyrics
func lyricsKey(t Track) string {
	return t.ID + "|" + t.Filename
}

// ==================== art.go ====================

// Cover art: fetch a track's thumbnail and hand it to the terminal, as a real
// image where that is possible and as a braille drawing everywhere else.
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

// ==================== art_image.go ====================

// Cover art for terminals that speak Kitty's graphics protocol.
const artImageID = 70707

func kittySupported() bool {
	switch strings.ToLower(os.Getenv("EKTARA_ART")) {
	case "off", "none", "blocky", "braille", "text":
		return false
	case "on", "image", "kitty", "graphics":
		return true
	}
	if os.Getenv("KITTY_WINDOW_ID") != "" {
		return true
	}
	switch os.Getenv("TERM_PROGRAM") {
	case "WezTerm", "wezterm", "ghostty", "Ghostty", "kitty":
		return true
	}
	return strings.Contains(os.Getenv("TERM"), "kitty")
}

func artImageClear() string {
	return "\x1b_Ga=d,d=I,i=" + strconv.Itoa(artImageID) + ",q=2\x1b\\"
}

// artImagePlace draws png in a cols by rows box at col,row, leaving the cursor
// where it was. z=1 keeps it above the panel background; C=1 stops Kitty moving
// the cursor.
func artImagePlace(col, row, cols, rows int, png []byte) string {
	data := base64.StdEncoding.EncodeToString(png)

	var b strings.Builder
	b.WriteString("\x1b7")
	fmt.Fprintf(&b, "\x1b[%d;%dH", row+1, col+1)

	for first := true; len(data) > 0; first = false {
		n := min(len(data), 4096)
		part := data[:n]
		data = data[n:]

		more := 0
		if len(data) > 0 {
			more = 1
		}
		if first {
			fmt.Fprintf(&b, "\x1b_Ga=T,f=100,i=%d,q=2,C=1,z=1,c=%d,r=%d,m=%d;%s\x1b\\",
				artImageID, cols, rows, more, part)
		} else {
			fmt.Fprintf(&b, "\x1b_Gm=%d;%s\x1b\\", more, part)
		}
	}

	b.WriteString("\x1b8")
	return b.String()
}

// ==================== presence.go ====================

// Where the status button points.
const presenceSiteURL = "https://korrykatti.github.io/projects/ektara/"

// How long to wait before trying Discord again after it refused.
const presenceRetryEvery = 10 * time.Second

// Bounds the liveness check. The same figure the client library uses, so the two
// agree about what counts as reachable.
const presenceDialTimeout = 2 * time.Second

// One thing the Discord status can be showing. A value rather than handed straight
// to the client, because what Discord should be showing has to outlive the attempt
// to tell it.
type discordActivity struct {
	playing bool // false for the status shown when nothing is playing
	track   Track
	// When playback began, not when this was sent, so a status that survives a
	// reconnect still says how far into the song the listener is.
	start time.Time
}

// The payload the client is given.
func (a discordActivity) activity() client.Activity {
	siteButton := client.Button{
		Label: "Get Ektara",
		Url:   presenceSiteURL,
	}

	if !a.playing {
		return client.Activity{
			State:      "Idle",
			Details:    "No song playing",
			LargeImage: "ektara",
			LargeText:  "Ektara",
			SmallImage: "playing",
			SmallText:  "Idle",
			Buttons:    []*client.Button{&siteButton},
		}
	}

	t := a.track

	largeImage := "playing"
	buttons := []*client.Button{&siteButton}
	if t.ID != "" {
		// already inside the id check, so thumbnailURL cannot answer empty here
		largeImage = thumbnailURL(t.ID)
		pageURL := t.PageURL
		if pageURL == "" {
			pageURL = "https://www.youtube.com/watch?v=" + t.ID
		}
		buttons = append(buttons, &client.Button{
			Label: "Watch on YouTube",
			Url:   pageURL,
		})
	}

	return client.Activity{
		State:      "Listening to music",
		Details:    t.Title,
		LargeImage: largeImage,
		LargeText:  t.Title,
		SmallImage: "ektara",
		SmallText:  "Ektara",
		Timestamps: &client.Timestamps{
			Start: &a.start,
		},
		Buttons: buttons,
	}
}

// Everything the presence needs from Discord itself. An interface so the
// reconnecting can be tested without a Discord to reconnect to.
type discord interface {
	// Performs the handshake. Only reached after logout, because the library skips
	// the handshake when it believes it is already in.
	login(appID string) error

	// Clears the library's belief that it is connected.
	logout()

	// Whether Discord is still listening on its socket.
	alive() bool

	// Hands over one status.
	send(client.Activity) error
}

// Discord, as the client library actually reaches it.
type realDiscord struct{}

func (realDiscord) login(appID string) error { return client.Login(appID) }

func (realDiscord) logout() { client.Logout() }

func (realDiscord) alive() bool { return discordAlive() }

// 2 means listening to
// i think i should have one for streaming
const activityTypeListening = 2

type presencePayload struct {
	Details    string                    `json:"details,omitempty"`
	State      string                    `json:"state,omitempty"`
	Assets     client.PayloadAssets      `json:"assets,omitempty"`
	Party      *client.PayloadParty      `json:"party,omitempty"`
	Timestamps *client.PayloadTimestamps `json:"timestamps,omitempty"`
	Secrets    *client.PayloadSecrets    `json:"secrets,omitempty"`
	Buttons    []*client.PayloadButton   `json:"buttons,omitempty"`
	Type       int                       `json:"type"`
}

type presenceArgs struct {
	Pid      int              `json:"pid"`
	Activity *presencePayload `json:"activity"`
}

type presenceFrame struct {
	Cmd   string       `json:"cmd"`
	Args  presenceArgs `json:"args"`
	Nonce string       `json:"nonce"`
}

func presenceNonce() string {
	buf := make([]byte, 16)
	if _, err := crand.Read(buf); err != nil {
		return "ektara-presence"
	}
	buf[6] = (buf[6] & 0x0f) | 0x40
	return fmt.Sprintf("%x-%x-%x-%x-%x", buf[0:4], buf[4:6], buf[6:8], buf[8:10], buf[10:])
}

func (realDiscord) send(a client.Activity) error {
	payload := &presencePayload{
		Type:    activityTypeListening,
		Details: a.Details,
		State:   a.State,
		Assets: client.PayloadAssets{
			LargeImage: a.LargeImage,
			LargeText:  a.LargeText,
			SmallImage: a.SmallImage,
			SmallText:  a.SmallText,
		},
	}

	if a.Timestamps != nil && a.Timestamps.Start != nil {
		start := uint64(a.Timestamps.Start.UnixNano() / 1e6)
		payload.Timestamps = &client.PayloadTimestamps{Start: &start}
		if a.Timestamps.End != nil {
			end := uint64(a.Timestamps.End.UnixNano() / 1e6)
			payload.Timestamps.End = &end
		}
	}
	if a.Party != nil {
		payload.Party = &client.PayloadParty{ID: a.Party.ID, Size: [2]int{a.Party.Players, a.Party.MaxPlayers}}
	}
	if a.Secrets != nil {
		payload.Secrets = &client.PayloadSecrets{Join: a.Secrets.Join, Match: a.Secrets.Match, Spectate: a.Secrets.Spectate}
	}
	for _, btn := range a.Buttons {
		payload.Buttons = append(payload.Buttons, &client.PayloadButton{Label: btn.Label, Url: btn.Url})
	}

	frame, err := json.Marshal(presenceFrame{
		Cmd: "SET_ACTIVITY",
		Args: presenceArgs{
			Pid:      os.Getpid(),
			Activity: payload,
		},
		Nonce: presenceNonce(),
	})
	if err != nil {
		return err
	}
	ipc.Send(1, string(frame))
	return nil
}

// Whether Discord is still listening on its socket. The client cannot answer this,
// and dialing is the only way to find out.
//
// Windows is skipped: there the client talks to a named pipe rather than a file in
// a directory.
func discordAlive() bool {
	if runtime.GOOS == "windows" {
		return true
	}

	// the same path and socket name the client itself uses
	path := filepath.Join(ipc.GetIpcPath(), "discord-ipc-0")

	conn, err := net.DialTimeout("unix", path, presenceDialTimeout)
	if err != nil {
		return false
	}
	// the probe opened a connection and has no use for it
	conn.Close()
	return true
}

// The Discord connection, and what we last asked it to show.
//
// The client library cannot be asked whether it is connected and will not try
// again on its own, so the connection state is kept here, where it can be
// examined, and the thing to show is held rather than fired and forgotten.
type presence struct {
	d     discord
	appID string

	// Guards everything below, and is held across the send as well as around the
	// fields, so two tracks changing in quick succession do not interleave their
	// writes on the one socket.
	mu sync.Mutex

	// Whether we believe the handshake is in place. A belief rather than a fact:
	// nothing in the library reports the far end closing.
	connected bool

	// What the next successful send should carry, so a reconnect with nothing to
	// say does not leave the status blank until the next track comes round.
	wanted discordActivity

	// When to try again. The zero value means never tried, so try at once.
	retryAt time.Time

	// Records that a failure has already been logged, so a Discord that stays
	// closed does not write the same line every ten seconds.
	complained bool
}

// One for the given application. Does not connect: the first set does that.
func newPresence(appID string) *presence {
	return &presence{d: realDiscord{}, appID: appID}
}

// Performs the handshake and reports whether it worked.
//
// The logout first is deliberate and not tidiness: the library skips the handshake
// if it believes it is already logged in, so after Discord has restarted a bare
// login would return success while doing nothing at all.
func (p *presence) connect() error {
	p.d.logout()
	return p.d.login(p.appID)
}

// The whole connection story: make sure there is a live connection, then hand over
// what was last wanted.
//
// The caller holds the lock. Nothing here reports failure upwards: a Discord that
// is not there is an ordinary state, not an error.
func (p *presence) send() {
	if !p.connected {
		if err := p.connect(); err != nil {
			p.connected = false
			p.retryAt = time.Now().Add(presenceRetryEvery)
			if !p.complained {
				log.Printf("Discord rich presence unavailable: %v", err)
				p.complained = true
			}
			return
		}
		p.connected = true
		p.retryAt = time.Time{}
		p.complained = false
	}

	// The handshake succeeded, but the far end can still have gone away since:
	// Discord restarted a moment ago and the library is none the wiser.
	if !p.d.alive() {
		p.connected = false
		p.retryAt = time.Now().Add(presenceRetryEvery)
		return
	}

	// The return value is checked anyway, even though it is always nil, because
	// the library reports a failed write by printing it rather than by saying so.
	if err := p.d.send(p.wanted.activity()); err != nil {
		p.connected = false
		p.retryAt = time.Now().Add(presenceRetryEvery)
		log.Printf("update Discord activity: %v", err)
	}
}

// Records what should be showing and puts it to Discord, reconnecting if that is
// what it takes.
//
// Does socket work, so it belongs on a command goroutine rather than in Update.
func (p *presence) set(a discordActivity) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.wanted = a
	p.send()
}

// Sets the status to a playing song.
func (p *presence) showCmd(t Track, start time.Time) tea.Cmd {
	return func() tea.Msg {
		p.set(discordActivity{playing: true, track: t, start: start})
		return nil
	}
}

// Sets the status to nothing playing.
func (p *presence) hideCmd() tea.Cmd {
	return func() tea.Msg {
		p.set(discordActivity{})
		return nil
	}
}

// Asks Discord again, but only when that is worth doing.
//
// Returns nil in the ordinary case, so it can go into every return path of the
// tick. Only while disconnected, only once the wait has passed, and only while
// something is playing.
func (p *presence) retryCmd() tea.Cmd {
	p.mu.Lock()
	due := !p.connected && p.wanted.playing &&
		!p.retryAt.IsZero() && time.Now().After(p.retryAt)
	p.mu.Unlock()

	if !due {
		return nil
	}

	return func() tea.Msg {
		p.set(p.wanted)
		return nil
	}
}

// ==================== search_cache.go ====================

// Search results are remembered, so searching twice does not ask YouTube twice
// and so the program still works when YouTube says no.
//
// The cache is generous on purpose: recent results are used without asking, older
// ones when asking has failed, because a block lasts for hours and an old answer
// beats no answer.
// How long a cached answer is used without asking YouTube whether it is still
// right.
const searchCacheFreshFor = 7 * 24 * time.Hour

// How long an answer is kept before being thrown away. Much longer than the fresh
// window: an old answer is what falls back when YouTube is blocking.
const searchCacheKeptFor = 90 * 24 * time.Hour

// Adds the table the answers live in.
func initSearchCache(db *sql.DB) error {
	_, err := db.Exec(`
	CREATE TABLE IF NOT EXISTS search_cache(
		query TEXT PRIMARY KEY,
		results TEXT NOT NULL,
		fetched_at INTEGER NOT NULL
	)
	`)
	return err
}

// Makes the same search always use the same key.
func normaliseQuery(query string) string {
	return strings.ToLower(strings.TrimSpace(query))
}

// The remembered answer for a query, and whether it was fresh enough to use
// without asking YouTube again. A cache that cannot be read is not worth failing
// a search over.
func cachedSearch(db *sql.DB, query string) (videos []video, fresh bool) {
	var (
		results   string
		fetchedAt int64
	)
	err := db.QueryRow(
		"SELECT results, fetched_at FROM search_cache WHERE query = ?",
		normaliseQuery(query),
	).Scan(&results, &fetchedAt)
	if err != nil {
		return nil, false
	}

	if err := json.Unmarshal([]byte(results), &videos); err != nil {
		return nil, false
	}

	return videos, time.Since(time.Unix(fetchedAt, 0)) < searchCacheFreshFor
}

// Remembers an answer. Errors are logged and otherwise ignored: a search that
// worked should not be reported as failed because it could not be written down.
func storeSearch(db *sql.DB, query string, videos []video) {
	results, err := json.Marshal(videos)
	if err != nil {
		log.Printf("cache search %q: %v", query, err)
		return
	}

	_, err = db.Exec(`
	INSERT INTO search_cache (query, results, fetched_at) VALUES (?,?,?)
	ON CONFLICT(query) DO UPDATE SET
		results = excluded.results,
		fetched_at = excluded.fetched_at
	`,
		normaliseQuery(query), string(results), time.Now().Unix(),
	)
	if err != nil {
		log.Printf("cache search %q: %v", query, err)
	}
}

// Removes expired search results while keeping lyrics and genre cached permanently
func pruneSearchCache(db *sql.DB) {
	cutoff := time.Now().Add(-searchCacheKeptFor).Unix()
	if _, err := db.Exec(
		"DELETE FROM search_cache WHERE fetched_at < ? AND query NOT LIKE ? AND query NOT LIKE ?", cutoff, lyricsCachePrefix+"%", genreCachePrefix+"%",
	); err != nil {
		log.Printf("prune search cache :%v", err)
	}
}

// ==================== paths.go ====================

// Where the program keeps its files, following the XDG Base Directory
// Specification so it behaves the same from anywhere:
//
//	~/.local/share/ektara/songs.db   history, cover art, search cache
//	~/.local/share/ektara/music/     downloaded mp3s
//	~/.local/state/ektara/ektara.log the log
//	~/.config/ektara/                nothing yet, for settings one day
//
// One of the XDG base directories, falling back to the specification's default.
func xdgDir(envVar, fallback string) string {
	if dir := os.Getenv(envVar); dir != "" {
		return dir
	}

	home, err := os.UserHomeDir()
	if err != nil {
		// Rather than guessing somewhere, the caller gets this and says so.
		return ""
	}

	return filepath.Join(home, fallback)
}

// os.MkdirAll that names the path it was given.
func makeDir(path string) error {
	if err := os.MkdirAll(path, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	return nil
}

// The data the program keeps between runs and would be sad to lose.
func libraryDir() (string, error) {
	dir := filepath.Join(xdgDir("XDG_DATA_HOME", filepath.Join(".local", "share")), "ektara")
	if dir == "" {
		return "", fmt.Errorf("no home directory to keep the database in")
	}
	return dir, makeDir(dir)
}

// Its own folder so the database is not among the mp3s.
func musicDir() (string, error) {
	dir := filepath.Join(xdgDir("XDG_DATA_HOME", filepath.Join(".local", "share")), "ektara", "music")
	if dir == "" {
		return "", fmt.Errorf("no home directory to keep downloads in")
	}
	return dir, makeDir(dir)
}

// For what changes every run and is not worth keeping.
func stateDir() (string, error) {
	dir := filepath.Join(xdgDir("XDG_STATE_HOME", filepath.Join(".local", "state")), "ektara")
	if dir == "" {
		return "", fmt.Errorf("no home directory to keep the log in")
	}
	return dir, makeDir(dir)
}

func logPath() (string, error) {
	dir, err := stateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "ektara.log"), nil
}

func dbPath() (string, error) {
	dir, err := libraryDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "songs.db"), nil
}

// The full path of a track, worked out from wherever the library is now.
func musicPath(name string) (string, error) {
	dir, err := musicDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, filepath.Base(name)), nil
}

// ==================== limiter.go ====================

// Paces requests to YouTube without getting in the way of normal listening.
// A bucket holding a handful of requests that refills slowly. A burst of ten
// requests is what makes YouTube answer "Sign in to confirm you're not a bot".
type burstLimiter struct {
	// Guards the whole bucket; wait is called from background commands.
	mu sync.Mutex

	// How many requests can be made right now, and as many as it will ever hold. A
	// float because time earns a fraction of a request at a time.
	tokens   float64
	capacity float64

	// How long it takes to earn one whole request.
	refill time.Duration

	// When the bucket was last looked at. Set into the future while a caller is
	// waiting, which is how waiting callers queue up behind each other.
	last time.Time

	// Swapped out in the tests, so one can run a minute of waiting without a
	// minute of waiting.
	now   func() time.Time
	sleep func(time.Duration)
}

// Lets capacity requests straight through, then earns one more every refill until
// it is back to full.
func newBurstLimiter(capacity int, refill time.Duration) *burstLimiter {
	return &burstLimiter{
		tokens:   float64(capacity),
		capacity: float64(capacity),
		refill:   refill,
		now:      time.Now,
		sleep:    time.Sleep,
	}
}

// Blocks until a request may be made.
func (l *burstLimiter) wait() {
	l.mu.Lock()

	// Credit whatever has been earned since the last look. A negative elapsed means
	// a previous caller is already waiting for this instant, and the queue below
	// handles it.
	now := l.now()
	if elapsed := now.Sub(l.last); elapsed > 0 {
		l.tokens += float64(elapsed) / float64(l.refill)
		if l.tokens > l.capacity {
			l.tokens = l.capacity
		}
	}
	l.last = now

	if l.tokens >= 1 {
		l.tokens--
		l.mu.Unlock()
		return
	}

	// Empty, so this caller has to wait. last jumps forward by the length of the
	// wait, which is what makes the next caller wait behind this one rather than
	// alongside it.
	missed := 1 - l.tokens
	shortfall := time.Duration(missed * float64(l.refill))
	l.last = now.Add(shortfall)
	l.tokens = 0
	l.mu.Unlock()

	l.sleep(shortfall)
}

// Shared by every request the program makes to YouTube, so a search and a stream
// resolution spend from the same budget.
var youtubeLimiter = newBurstLimiter(10, 5*time.Second)

// ==================== sgr.go ====================

// A small model of what a terminal does with colour codes, so a test can see which
// cells are actually painted.

// The colour state part way through a line: the codes in force, or "" for the
// default.
type sgrState struct {
	fg, bg string
}

// Reads one escape sequence's worth of codes and returns the new state.
//
// 38 and 48 introduce a colour and take arguments that are not instructions, so
// they are consumed whole. A sequence setting only a foreground leaves the
// background alone.
func (s sgrState) apply(codes string) sgrState {
	if codes == "" {
		return sgrState{} // a bare reset puts everything back to the default
	}

	parts := strings.Split(codes, ";")
	for i := 0; i < len(parts); {
		switch parts[i] {
		case "", "0":
			s = sgrState{}
			i++

		case "38", "48", "58":
			if i+1 >= len(parts) {
				i++
				continue
			}
			end := i + 2
			if parts[i+1] == "2" {
				end = i + 5
			}
			if end > len(parts) {
				end = len(parts)
			}
			value := strings.Join(parts[i:end], ";")
			switch parts[i] {
			case "38":
				s.fg = value
			case "48":
				s.bg = value
			}
			i = end

		case "39":
			s.fg = ""
			i++
		case "49":
			s.bg = ""
			i++
		default:
			i++ // bold and the rest: nothing this cares about
		}
	}

	return s
}

func (s sgrState) hasBackground() bool { return s.bg != "" }
