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
// Entry point: set up the log, open the library, create the one playe...

var (
	version = "dev"
	commit  = "unknown"
)

const discordAppID = "1553038133006704670"

// Fast enough for a smooth progress bar, slow enough to cost nothing.
// The one line --version prints. Everything a bug report needs to mat...
// --version answers and leaves, before the log file and the database are
// Nothing may write a log line to the terminal: the interface owns it...
// Created before the interface starts: it opens the audio device, whi...
// Discord is optional and nothing connects here. The model owns it, b...
const redrawEvery = 100 * time.Millisecond

func versionLine() string {
	return fmt.Sprintf("ektara %s (commit %s, %s, %s/%s)",
		version, commit, runtime.Version(), runtime.GOOS, runtime.GOARCH)
}

func main() {
	larp := flag.String("larp", "Ektara", "override the app header name")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(versionLine())
		return
	}

	appName := *larp
	if appName == "" {
		appName = "Ektara"
	}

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

	audio, err := newPlayer()
	if err != nil {
		fmt.Println("Could not open the audio player:", err)
		os.Exit(1)
	}
	defer audio.Close()

	program := tea.NewProgram(initialModel(db, audio, appName))
	if _, err := program.Run(); err != nil {
		fmt.Println("Alas, there's been an error:", err)
		os.Exit(1)
	}
}

// ==================== model.go ====================
// The model: what the interface remembers, and the three methods Bubb...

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
	// The choices down the left, in the order they are shown. The iota co...
)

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
// A track finished starting up, one way or the other, with whatever w...
type tickMsg time.Time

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
	// An empty list with no error means there is nothing to show, which i...
	forQueue bool
}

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
	// --- search screen ---
	menuCursor int

	searchInput string
	// The optional artist, and which of the two boxes has the focus.
	searchArtist string
	searchFocus  int
	// True when this screen wants a number rather than a name.
	askingCount bool
	// Remembers whether we came from "Online" or "Stream".
	searchWasStream bool
	// True from the moment enter is pressed until the results land.
	// --- the three list screens (results, files, history) ---
	// The history, most recent first. Kept on the model rather than read ...
	// --- the queue being built ---
	searching bool

	items      []item
	itemCursor int

	recent []Track

	queueWanted int
	queue       []Track

	// --- the player ---
	index int
	track Track
	// A pointer because there is one mpv instance for the whole session.
	// The truth about the player; the mpv instance is told what they say,...
	player  audio
	loading bool

	paused bool
	muted  bool
	volume float64

	// Copied out of the audio on every tick. Nothing else sets them.
	elapsed time.Duration
	length  time.Duration

	// A short lived message, for "shuffle on" and "volume 60%".
	// The most recent playback failure, kept until something replaces it....
	notice      string
	noticeUntil time.Time

	lastError string

	// Counts ticks, only to move the animation shown while a background job runs.
	// When playback began. Discord is given the same time, which is what ...
	// Worked out once and then never touched, so it does not flicker on e...
	// The cover for the current track, already drawn as text, with the tr...
	spin int

	startTime time.Time

	greeting string

	art    string
	artKey string
	// set when the terminal is showing the real picture rather than a drawing
	artImage bool

	// Tracks which song the lyrics belong to and whether lookup failed
	lyrics    lyrics
	lyricsFor string
	// Remembers the previous screen so closing lyrics returns there
	// Where the words are scrolled to, and whether the user put them there.
	lyricsFrom    mode
	lyricsLoading bool
	lyricsFailed  bool

	lyricsTop    int
	lyricsPinned bool
	// How late (+) or early (-) the words run, in this track's session.
	lyricOffset time.Duration

	// A pointer because there is one for the session, and it carries its own lock.
	// Whether the queue was already shuffled, so turning shuffle on part way
	// true from the moment a queue starts until it runs out or program ts...
	presence *presence

	wasShuffled bool

	rolling bool

	// Name shown in the app header.
	appName string

	// the playlists
	playlists          []Playlist
	selectedPlaylistID int64
}

// One row in a list screen.
// True for a search result that has to be saved before it can play: p...
type item struct {
	title string
	track Track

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
		// Made here rather than passed in, so there is no way to build a model
		// Called once at the start. Starting the tick here is what gets the c...
		// The status goes up as a command rather than written here, because i...
		// Presence gets its turn here rather than inside onTick, which returns
		// A model built by hand has no presence, and the clock runs whether o...
		volume: 1.0,

		presence: newPresence(discordAppID),
		greeting: timeMsg(),
	}
}

func (m model) Init() tea.Cmd {

	var cmds []tea.Cmd
	if m.db != nil {
		cmds = append(cmds, recentCmd(m.db))
	}

	return tea.Batch(append(cmds, tick(), m.presence.hideCmd())...)
}

func (m model) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	switch message := message.(type) {

	case tea.WindowSizeMsg:
		m.width = message.Width
		m.height = message.Height
		m.art = ""
		m.artKey = ""
		m.artImage = false
		return m, tea.Batch(m.wantArt(), artPlaceTick())

	case tickMsg:

		next, cmd := m.onTick()

		if m.presence != nil {
			if retry := m.presence.retryCmd(); retry != nil {
				cmd = tea.Batch(cmd, retry)
			}
		}
		return next, cmd

	case trackOpenedMsg:
		return m.onTrackOpened(message)

	case searchedMsg:
		return m.onSearched(message)

	case downloadedMsg:
		return m.onDownloaded(message)

	case recentMsg:
		m.recent = message.tracks
		return m, nil

	case artMsg:
		return m.onArt(message)

	case artPlaceMsg:
		return m.onArtPlace()

	case lyricsMsg:
		return m.onLyrics(message)

	case genresMsg:
		return m.onGenres(message)

	case playlistsMsg:
		if message.err != nil {
			m.say("Could not load playlists: " + message.err.Error())
			return m, nil
		}
		m.playlists = message.playlists
		m.mode = modePlaylists
		m.itemCursor = 0
		// something to display playlist here
		return m, nil

	case playlistTracksMsg:
		if message.playlistID != m.selectedPlaylistID {
			return m, nil // stale response
			// The drawing goes to the alternate screen, so every frame starts fro...
		}
		if message.err != nil {
			m.say("Could not load playlist: " + message.err.Error())
			return m, nil
		}
		m.items = tracksToItems(message.tracks)
		m.itemCursor = 0
		m.mode = modePlaylistTracks
		return m, nil

	case tea.KeyPressMsg:
		return m.onKey(message)
	}

	return m, nil
}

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

	view := tea.NewView(s)
	view.AltScreen = true
	return view
}

// ==================== keys.go ====================
// The keys: every key press, and which screen it belongs to. A handle...

func (m model) onKey(key tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// ctrl+c always quits, so no screen can trap the user.
	if key.String() == "ctrl+c" {
		return m.quit()
	}

	// Music keys work on every screen, except the search box where keys are used for typing
	if m.mode != modeSearch {
		if next, cmd, handled := m.transportKey(key); handled {
			return next, cmd
		}
	}

	switch m.mode {
	case modeMenu:
		return m.onMenuKey(key)
	case modeHome:
		return m.onHomeKey(key)
	case modeSearch:
		return m.onSearchKey(key)
	case modeResults, modeFiles, modeHistory:
		return m.onListKey(key)
	case modePlaying:
		return m.onPlayerKey(key)
	case modeLyrics:
		return m.onLyricsKey(key)
	}

	return m, nil
}

func (m model) onMenuKey(key tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch key.String() {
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
		choiceIndex := int(key.String()[0] - '1')
		if choiceIndex < len(menuItems) {
			m.menuCursor = choiceIndex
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
	// Leaving while a search is out cancels its result, so a late answer ...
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

func (m model) onSearchKey(key tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch key.String() {
	case "esc":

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
	if !m.searching && len(key.Key().Text) > 0 {
		if m.askingCount || m.searchFocus == 0 {
			m.searchInput += key.Key().Text
		} else {
			m.searchArtist += key.Key().Text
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
	count := 0
	if _, err := fmt.Sscanf(strings.TrimSpace(m.searchInput), "%d", &count); err != nil || count < 1 {
		m.mode = modeMenu
		m.say("That is not a number of tracks.")
		return m, nil
	}

	if count == 1 {
		m.queueWanted = 0
		m.mode = modeMenu
		return m, nil
	}

	m.queueWanted = count
	// Appends tracks to the current queue if playing; otherwise starts a new queue
	if !m.rolling {
		m.queue = nil
	}
	m.mode = modeMenu
	m.menuCursor = 0
	return m, nil
}

func (m model) onListKey(key tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch key.String() {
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
		adding := key.String() == "e"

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
			// Handle music keys on any screen, pass other keys through, and ignor...
		}
		if adding {
			return m.enqueue(picked.track)
		}
		return m.playQueue([]Track{picked.track})
	}

	return m, nil
}

func (m model) transportKey(key tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {

	// Keeps lyrics visible while the audio is loading
	// On the words screen the arrows move the text instead of the music. ...
	// The arrow keys seek through the track. h and l used to do it as well,
	if key.String() == "l" {
		next, cmd := m.toggleLyrics()
		return next, cmd, true
	}

	if m.mode == modeLyrics {
		if step := lyricScrollStep(key.String()); step != 0 {
			next, cmd := m.scrollLyrics(step)
			return next, cmd, true
		}
		if len(m.lyrics.Synced) > 0 {
			switch key.String() {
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
	switch key.String() {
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
// Scrolls the words instead of seeking, which is what the arrows do e...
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

func (m model) scrollLyrics(delta int) (tea.Model, tea.Cmd) {
	if !m.lyricsPinned {
		m.lyricsTop = m.followStart()
		m.lyricsPinned = true
	}
	m.lyricsTop = max(0, min(m.lyricsTop+delta, m.lyricsTopLimit()))
	return m, nil
}

func (m model) onHomeKey(key tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch key.String() {
	case "esc", "q":
		m.mode = modeMenu
		return m, nil
	}
	return m, nil
}

func (m model) onLyricsKey(key tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch key.String() {
	case "esc", "q":
		return m.toggleLyrics()
	}
	return m, nil
}

func (m model) onPlayerKey(key tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch key.String() {
	case "esc", "q":
		return m.leavePlayer()
	}

	// everythig else here is the music , handlede exacactly as it is everywhere else
	next, cmd, _ := m.transportKey(key)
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
// Commands: work too slow to do on the goroutine that draws. Each run...
// Fetches track genres in the background, using cached results when a...
// Opens a track. A stream asks yt-dlp to resolve a media url first, s...
// Reads the history in the background, so the first screen has someth...
func tick() tea.Cmd {
	return tea.Tick(redrawEvery, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

func genreCmd(db *sql.DB, t Track) tea.Cmd {
	return func() tea.Msg {
		result := genresMsg{forTrack: lyricsKey(t)}
		genres, err := findGenres(context.TODO(), db, t)
		if err != nil {
			result.err = err
			return result
		}
		result.genres = genres
		return result
	}
}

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

func recentCmd(db *sql.DB) tea.Cmd {
	return func() tea.Msg {
		tracks, err := historyTracks(db)
		if err != nil {
			// no history is not a reason to refuse to start
			// Downloads a YouTube video as MP3 and returns the track
			// Fetches lyrics with retries, caches found results (including no lyr...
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

func downloadCmd(id, title, artistHint string, forQueue bool) tea.Cmd {
	return func() tea.Msg {
		track, err := downloadVideo(id, title)
		track.ArtistHint = artistHint
		return downloadedMsg{track: track, err: err, forQueue: forQueue}
	}
}

func lyricsCmd(db *sql.DB, t Track) tea.Cmd {
	return func() tea.Msg {
		result := lyricsMsg{forTrack: lyricsKey(t)}
		if db != nil {
			if remembered, ok := cachedLyrics(db, t.ID); ok {
				result.lyrics = remembered
				return result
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
				result.lyrics = found.asLyrics()
			}
			// Cache valid responses even when no lyrics are found
			if db != nil {
				storeLyrics(db, t, result.lyrics)
			}
			return result
		}
		result.err = lastErr
		return result
	}
}

// ==================== queue.go ====================
// Playback: starting tracks, the queue, the tick that watches them, a...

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
	// Adds a track to the queue without interrupting playback; plays it i...
	m.wasShuffled = m.opts.shuffle
	if m.opts.shuffle {
		shuffleQueue(m.queue)
	}

	return m, m.startTrack()
}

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
	// Discord is told straight away rather than waiting for the audio, be...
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

	// Fetch lyrics in advance and reset them when the track changes
	m.lyrics = lyrics{}
	m.lyricsLoading = true
	m.lyricsFailed = false
	m.lyricsFor = lyricsKey(m.track)
	m.lyricsPinned = false
	m.lyricsTop = 0
	m.lyricOffset = 0

	// onTick already renews this chain, so starting another would double the refresh rate
	// Genres are only looked up when the track has none. The answer arrives
	// Ends the audio but keeps the player, and the open device, ready for...
	cmds := []tea.Cmd{
		openTrackCmd(m.player, m.track),
		m.presence.showCmd(m.track, m.startTime),
		artCmd(m.track, m.artWidth(), m.artRows()),
		lyricsCmd(m.db, m.track),
	}
	if hadImage {
		cmds = append(cmds, tea.Raw(artImageClear()))
	}

	if needsGenres(m.track) {
		cmds = append(cmds, genreCmd(m.db, m.track))
	}
	return tea.Batch(cmds...)
}

func (m *model) stopTrack() {
	if m.player != nil {
		m.player.Stop()
	}
}

// Apply lyrics only if the track hasn't changed
func (m model) onLyrics(loadedLyrics lyricsMsg) (tea.Model, tea.Cmd) {
	if loadedLyrics.forTrack != m.lyricsFor {
		return m, nil
	}
	m.lyricsLoading = false
	if loadedLyrics.err != nil {
		log.Printf("lyrics %s: %v", m.track.label(), loadedLyrics.err)
		m.lyrics = lyrics{}
		m.lyricsFailed = true
		return m, nil
	}
	m.lyrics = loadedLyrics.lyrics
	return m, nil
}

// Updates track and queue genres only if the track is still the same
// A failed lookup is not "no genres": nothing is cached, so the next
func (m model) onGenres(loadedGenres genresMsg) (tea.Model, tea.Cmd) {
	if loadedGenres.forTrack != lyricsKey(m.track) {
		return m, nil
	}
	if loadedGenres.err != nil {

		log.Printf("genres %s: %v", m.track.label(), loadedGenres.err)
		return m, nil
	}
	m.track.Genres = loadedGenres.genres
	if len(m.queue) > 0 {
		m.queue[m.index%len(m.queue)].Genres = loadedGenres.genres
	}
	return m, nil

}

func (m model) move(delta int) (tea.Model, tea.Cmd) {
	// nothing queued
	// Shuffle switched on part way through: shuffle what is left, so the ...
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
	// The audio is stopped here, right now, and not from inside a command...
	return m, m.presence.hideCmd()
}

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
	// Runs ten times a second: sees whether the track has finished, copie...
	// notices and expiries
	// Track playback progress , not screen mode , so the progress bar kee...
	m.startTime = m.startTime.Add(-delta)
	return m, m.presence.showCmd(m.track, m.startTime)
}

func (m model) onTick() (tea.Model, tea.Cmd) {
	m.spin++

	if m.notice != "" && time.Now().After(m.noticeUntil) {
		m.notice = ""
	}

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
			// The length mpv knows, so the history has it even for a local file w...
			next, cmd := m.move(1)
			return next, tea.Batch(cmd, tick())
		}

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
func (m *model) say(text string) {
	m.notice = text
	m.noticeUntil = time.Now().Add(2 * time.Second)
}

func (m model) onTrackOpened(opened trackOpenedMsg) (tea.Model, tea.Cmd) {
	m.loading = false

	if opened.err != nil {
		log.Printf("open %s: %v", m.track.label(), opened.err)
		m.lastError = "Could not play " + m.track.label()
		return m.move(1) // carry on rather than sitting on a dead screen
		// The genre lookup can finish while the audio is still opening. Keep ...
		// What we learned about the music, on to the track playing and to the...
	}

	m.lastError = ""

	if len(m.track.Genres) > 0 {
		opened.track.Genres = m.track.Genres
	}

	if len(m.queue) > 0 {
		m.queue[m.index%len(m.queue)] = opened.track
	}
	m.track = opened.track
	m.track.fillFromTitle()

	if m.player != nil {
		// The model's own volume, so a new track does not reset the level.
		m.player.SetVolume(m.soundVolume())
		// It loaded paused, so the sound starts now rather than a second early.
		m.player.Play()
	}

	return m, nil
}

func (m model) onSearched(searched searchedMsg) (tea.Model, tea.Cmd) {
	// The user pressed esc and left while this was out, so this answer is stale.
	// A result from "Stream" is ready to play as it is; one from "Online"...
	if !m.searching {
		return m, nil
	}
	m.searching = false

	if searched.err != nil {
		m.say("Search failed: " + searched.err.Error())
		m.mode = modeMenu
		return m, nil
	}
	if len(searched.videos) == 0 {
		m.say("No videos found.")
		m.mode = modeMenu
		return m, nil
	}

	items := make([]item, 0, len(searched.videos))
	for _, video := range searched.videos {
		row := item{title: video.Title, track: Track{ID: video.ID, Title: video.Title}}
		row.track.fillFromTitle()
		row.track.ArtistHint = strings.TrimSpace(m.searchArtist)
		if m.searchWasStream {
			row.track.PageURL = "https://www.youtube.com/watch?v=" + video.ID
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

func (m model) onDownloaded(downloaded downloadedMsg) (tea.Model, tea.Cmd) {
	if downloaded.err != nil {
		m.say("download failed: " + downloaded.err.Error())
		m.mode = modeMenu
		return m, nil
	}
	if downloaded.forQueue {
		return m.enqueue(downloaded.track)
	}
	return m.playQueue([]Track{downloaded.track})
}

// ==================== draw.go ====================
// The drawing: the styles, and the functions that turn the model into...
// The bar along the bottom, counting the line of border above it: fiv...

const (
	titleHeight = 1

	playerBlockHeight = 6

	centerControlsHeight = 4

	// The menu column, padding included.
	// The right-hand sidebar: song info, the player and up next. Its widt...
	// The least room the middle box is worth having. Below this it has to...
	// How wide the right-hand sidebar is, padding included: about two fif...
	// Whether there is room for the song-info sidebar beside the content....
	sidebarWidth = 18

	playerMinWidth = 36
	playerMaxWidth = 58

	narrowestContent = 28
)

func (m model) playerWidth() int {
	if m.width == 0 {
		return 44
	}
	width := m.width * 2 / 5
	if width < playerMinWidth {
		width = playerMinWidth
	}
	if width > playerMaxWidth {
		width = playerMaxWidth
	}
	return width
}

func (m model) showPlayer() bool {
	if m.width == 0 {
		return true // before the size is known: the first frame is nearly always normal
		// Whether there is room for the menu down the left as well as the con...
		// How many columns the middle box gets. Until the terminal has said h...
		// A floor, so the box is never so narrow that a two letter name is th...
		// How many lines the middle box has, once the title has taken its lin...
		// How many lines a screen may actually write: the box, less its own p...
		// The one colour that means "this is the important thing on screen": ...
		// Kept in one place so the colours can be changed without hunting thr...
		// The middle box. The cover art needs this background too, because a ...
		// The bar along the bottom. The border needs this as well as the text...
		// The column on the right, the same near black as the menu on the lef...
		// fg writes s in the style's colour without closing the colour afterw...
	}
	return m.width >= playerMinWidth+10
}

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

func (m model) contentWidth() int {
	if m.width == 0 {
		return 60
	}
	width := m.width
	if m.showSidebar() {
		width -= sidebarWidth
	}
	if m.showPlayer() {
		width -= m.playerWidth()
	}

	if width < 10 {
		width = 10
	}
	if width > m.width {
		return m.width
	}
	return width
}

func (m model) bodyHeight() int {
	if m.height == 0 {
		return 20
	}
	height := m.height - titleHeight
	if !m.showPlayer() {
		height -= playerBlockHeight
	}
	if height < 1 {
		return 1
	}
	return height
}

func (m model) contentHeight() int {
	if !m.showPlayer() {
		return m.bodyHeight()
	}
	height := m.bodyHeight() - centerControlsHeight
	if height < 1 {
		return 1
	}
	return height
}

func (m model) drawRows() int {
	rows := m.contentHeight() - 2 - m.errorRows()
	if rows < 1 {
		return 1
	}
	return rows
}

const accent = "#7C5CFF"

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

	contentPanel = lipgloss.Color("#160F0F")

	contentStyle = lipgloss.NewStyle().
			Padding(1, 2).
			Foreground(lipgloss.Color("#FFFFFF")).
			Background(contentPanel)

	playerPanel = lipgloss.Color("#1E1414")

	playerStyle = lipgloss.NewStyle().
			Padding(0, 2).
			Foreground(lipgloss.Color("#FFFFFF")).
			Background(playerPanel).
			BorderTop(true).
			BorderStyle(lipgloss.NormalBorder()).
			BorderForeground(lipgloss.Color("#3D2C2C")).
			BorderBackground(playerPanel)

	queuePanel = lipgloss.Color("#1E1414")

	titleTextStyle = lipgloss.NewStyle().Bold(true)
	dimStyle       = lipgloss.NewStyle().Foreground(lipgloss.Color("#808080"))
	cursorStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color(accent))
	errorStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("#FF6B6B"))
	greetingStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("#C4B5FD"))
	artistStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("#8BC34A"))
)

func fg(style lipgloss.Style, s string) string {
	if s == "" {
		return ""
	}
	return strings.TrimRight(style.Render(s), reset)
}

// Puts every attribute back to its default.
// A reset at the end of every line of a block of text.
// The fixed parts around whatever the current mode drew. Every screen...
// The song on its own, not the video title: the title is
// The album and genres without the artist: he is on the line
const reset = "\x1b[m"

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

	var builder strings.Builder

	builder.WriteString(fg(dimStyle, "MENU") + "\n\n")

	for i, text := range menuItems {
		marker := "  "
		line := text
		if i == m.menuCursor && (m.mode == modeMenu || m.mode == modeHome) {
			marker = fg(cursorStyle, "▸ ")
			line = fg(cursorStyle, text)
		}
		builder.WriteString(marker + line + "\n")
	}

	return builder.String()
}

func (m model) drawPlayerSidebar() string {
	inside := m.playerWidth() - 4
	if inside < 10 {
		inside = 10
	}
	var builder strings.Builder
	builder.WriteString(fg(dimStyle, "SONG INFO") + "\n\n")
	builder.WriteString(m.sidebarArt() + "\n")
	if m.track.Title == "" {
		builder.WriteString(fg(titleTextStyle, clip("Nothing playing", inside)) + "\n")
		builder.WriteString(fg(dimStyle, clip("Pick something to play.", inside)) + "\n\n")
	} else {

		builder.WriteString(fg(titleTextStyle, clip(m.track.name(), inside)) + "\n")
		builder.WriteString(fg(artistStyle, clip(m.track.Artist, inside)) + "\n")

		meta := m.metaLineWithoutArtist()
		if meta == "" {
			meta = m.subtitle()
		}
		builder.WriteString(fg(dimStyle, clip(meta, inside)) + "\n")
		if m.subtitle() != "" && m.metaLineWithoutArtist() != "" {
			builder.WriteString(fg(dimStyle, clip(m.subtitle(), inside)) + "\n")
		}
		builder.WriteString("\n")
	}
	builder.WriteString(m.drawSidebarTransport(inside) + "\n\n")
	builder.WriteString(m.drawQueue(inside))
	return builder.String()
}

func (m model) sidebarArt() string {
	rows := m.artRows()
	if rows < 1 {
		return ""
	}
	// the terminal paints the picture over this space
	// The bar along the bottom. Always drawn, even with nothing playing, ...
	if m.artImage && m.artKey == artKey(m.track, m.artWidth()) {
		return strings.Repeat("\n", rows-1)
	}
	if m.track.Title == "" {
		return coverArt(m.artWidth())
	}
	if art := m.trackArt(); art != "" {
		return art
	}
	var builder strings.Builder
	label := "no cover"
	if m.loading {
		label = spinFrame(m.spin) + " loading..."
	}
	builder.WriteString(fg(dimStyle, label) + "\n")
	for i := 1; i < rows; i++ {
		builder.WriteString("\n")
	}
	return builder.String()
}

func (m model) drawSidebarTransport(inside int) string {
	var builder strings.Builder
	if m.track.Title != "" && m.loading {
		builder.WriteString(fg(dimStyle, clip(spinFrame(m.spin)+" Loading "+m.track.Title, inside)) + "\n")
		builder.WriteString(fg(dimStyle, clip("esc back", inside)))
		return builder.String()
	}
	icon := "▶"
	if m.paused {
		icon = "❚❚"
	}
	times := fmt.Sprintf("%s / %s", clock(m.elapsed), clock(m.length))
	row := fmt.Sprintf("%s  %s  %s", icon, seekBar(m.elapsed, m.length, m.barWidthFor(inside)), times)
	builder.WriteString(clip(row, inside) + "\n\n")
	volume := fmt.Sprintf("vol %s %3d%%", volumeBar(m.soundVolume(), 8), int(m.volume*100+0.5))
	if m.muted {
		volume = fmt.Sprintf("vol %s%3d%% muted", volumeBar(0, 8), int(m.volume*100+0.5))
	}
	buttons := "a prev  d next"
	if gap := inside - lipgloss.Width(volume) - lipgloss.Width(buttons); gap >= 1 {
		volume += strings.Repeat(" ", gap) + buttons
	}
	builder.WriteString(clip(volume, inside))
	return builder.String()
}

func (m model) drawCenterInfo() string {
	inside := m.contentWidth() - 4
	if inside < 10 {
		inside = 10
	}
	var builder strings.Builder
	if m.track.Title != "" && m.loading {
		builder.WriteString(m.centred(clip(m.track.Title, inside), inside) + "\n")
		builder.WriteString(m.centred("esc back", inside))
		return builder.String()
	}
	builder.WriteString(fg(dimStyle, m.centred(clip("← → seek · a/d prev/next · p pause", inside), inside)) + "\n")
	builder.WriteString(fg(dimStyle, m.centred(clip(fmt.Sprintf("s shuffle %s · r repeat %s · l lyrics · q back · m mute", onOff(m.opts.shuffle), onOff(m.opts.repeat)), inside), inside)) + "\n")
	last := ""
	if len(m.queue) > 1 {
		last = fmt.Sprintf("queue: %d tracks", len(m.queue))
	}
	if m.notice != "" {
		last = m.notice
	}
	builder.WriteString(m.centred(last, inside))
	return builder.String()
}

func (m model) barWidthFor(inside int) int {
	width := inside - 2 - 4 - 5 - 3 - 5
	if width < 10 {
		return 10
	}
	return width
}

func (m model) drawQueue(inside int) string {
	var builder strings.Builder
	if len(m.queue) == 0 {
		builder.WriteString(fg(dimStyle, "UP NEXT") + "\n\n")
		builder.WriteString(fg(dimStyle, "Nothing queued."))
		return builder.String()
	}
	builder.WriteString(fg(dimStyle, "NOW PLAYING") + "\n\n")
	builder.WriteString(m.queueLine(m.index, true, inside) + "\n\n")
	builder.WriteString(fg(dimStyle, fmt.Sprintf("UP NEXT (%d)", len(m.queue)-1)) + "\n\n")
	start, rows := queueWindow(m.queue, m.index, m.queueRows())
	for i := range rows {
		if start+i == m.index {
			continue
		}
		builder.WriteString(m.queueLine(start+i, false, inside) + "\n")
	}
	return builder.String()
}

func (m model) queueLine(i int, nowPlaying bool, inside int) string {
	marker := "  "
	if nowPlaying {
		marker = fg(cursorStyle, "▸ ")
	}
	number := fg(dimStyle, fmt.Sprintf("%2d. ", i+1))
	return marker + number + clip(m.queue[i].Title, inside-6)
}

func (m model) drawPlayerBar() string {
	// Clip lines to the bar's width to prevent wrapping and pushing content off-screen.
	inside := m.width - 4 // two for the padding, two to spare
	// Show loading status on the bar so it doesn't look frozen, and limit...
	// Before anything has played there is no track, so the bar says so ra...
	// The title first and centred, because it is the one thing on the bar...
	// The icon says whether sound is coming out, because the elapsed time...
	var builder strings.Builder

	if m.track.Title != "" && m.loading {
		builder.WriteString(m.centred(clip(m.track.Title, inside), inside) + "\n")
		builder.WriteString(m.drawPlayerKeys(inside) + "\n")
		builder.WriteString(m.drawTransport(inside) + "\n")
		builder.WriteString(m.centred("esc back", inside))
		return builder.String()
	}

	if m.track.Title == "" {
		builder.WriteString("Nothing playing\n\n")
		builder.WriteString(m.drawPlayerKeys(inside) + "\n")
		builder.WriteString(m.drawTransport(inside) + "\n")
		builder.WriteString(clip(m.notice, inside))
		return builder.String()
	}

	builder.WriteString(m.centred(m.track.Title, inside) + "\n")

	icon := "▶"
	if m.paused {
		icon = "❚❚"
	}

	times := fmt.Sprintf("%s / %s", clock(m.elapsed), clock(m.length))
	row := fmt.Sprintf("%s  %s  %s", icon, seekBar(m.elapsed, m.length, m.barWidth()), times)
	builder.WriteString(m.centred(row, inside) + "\n")

	// Below the bar: the keys, then the volume and the transport buttons.
	// the last line is for whatever the player has just been told, such as
	// The line of key hints under the progress bar.
	// The line under the keys: the volume on the left, previous and next ...
	builder.WriteString(m.drawPlayerKeys(inside) + "\n")
	builder.WriteString(m.drawTransport(inside) + "\n")

	last := ""
	if len(m.queue) > 1 {
		last = fmt.Sprintf("queue: %d tracks", len(m.queue))
	}
	if m.notice != "" {
		last = m.notice
	}
	builder.WriteString(m.centred(last, inside))

	return builder.String()
}

func (m model) drawPlayerKeys(inside int) string {
	return fg(dimStyle, m.centred(clip(m.keyHints(), inside), inside))
}

func (m model) drawTransport(inside int) string {
	// no speaker glyph: a speaker is one of the wide emoji and takes two columns
	// A narrow terminal has room for the volume or the buttons but not bo...
	// s in the middle of a line width columns wide.
	// A bar for the volume, so the level can be seen rather than read.
	// How wide the progress bar can be. It shares a line with the icon an...
	// 2 for the padding, 2 for the icon, 4 for the spaces around the bar,...
	// The first screen: the greeting, the cover, and the recently played ...
	// The greeting is clipped: one line in the pool is long enough to wra...
	volume := fmt.Sprintf("vol %s %3d%%", volumeBar(m.soundVolume(), 10), int(m.volume*100+0.5))
	if m.muted {
		volume = fmt.Sprintf("vol %s%3d%% muted", volumeBar(0, 10), int(m.volume*100+0.5))
	}

	buttons := "prev (a)   next (d)"

	gap := inside - lipgloss.Width(volume) - lipgloss.Width(buttons)
	if gap < 1 {
		return clip(volume, inside)
	}

	return clip(volume+strings.Repeat(" ", gap)+buttons, inside)
}

func (m model) centred(s string, width int) string {
	s = clip(s, width)

	space := width - lipgloss.Width(s)
	if space <= 0 {
		return s
	}

	left := space / 2
	return strings.Repeat(" ", left) + s + strings.Repeat(" ", space-left)
}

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

func (m model) barWidth() int {

	width := m.width - 2 - 2 - 4 - 5 - 3 - 5
	if width < 10 {
		return 10
	}
	return width
}

func (m model) drawMenu() string {
	var builder strings.Builder

	builder.WriteString(fg(greetingStyle, clip(m.greeting, m.contentWidth()-6)) + "\n\n")
	builder.WriteString(m.drawHomeRecent())

	return m.frame(builder.String())
}

// The home screen: just the current time for now.
// so there will be playlists
// The "recently played" block on the first screen: the history the pr...
func (m model) drawHome() string {
	var builder strings.Builder

	now := time.Now()
	builder.WriteString(fg(titleTextStyle, "Home") + "\n\n")
	builder.WriteString(fg(greetingStyle, now.Format("15:04:05")) + "\n")
	builder.WriteString(fg(dimStyle, now.Format("Monday, 02 January 2006")) + "\n\n")
	builder.WriteString(fg(dimStyle, "esc back") + "\n")

	return m.frame(builder.String())
}

func (m model) drawHomeRecent() string {
	if len(m.recent) == 0 {
		return fg(dimStyle, "Nothing played yet. Pick Download or Offline to start.")
	}

	rows := m.drawRows() - 3
	if rows < 1 {
		return ""
	}

	var builder strings.Builder
	builder.WriteString(fg(titleTextStyle, "RECENTLY PLAYED") + "\n")

	visibleCount := len(m.recent)
	if visibleCount > rows {
		visibleCount = rows
	}

	for _, track := range m.recent[:visibleCount] {
		builder.WriteString("  " + clip(track.Title, m.contentWidth()-6) + "\n")
	}

	// say how much was left out, so a short list is not mistaken for all of it
	// Turns the rows the art is allowed into the width to draw it at.
	// a cap, so a tall terminal does not get a picture wider than the scr...
	if len(m.recent) > visibleCount {
		builder.WriteString(fg(dimStyle, fmt.Sprintf("  and %d more", len(m.recent)-visibleCount)) + "\n")
	}

	return builder.String()
}

func (m model) sidebarArtRows() int {
	rows := m.bodyHeight() - 13
	if rows < 1 {
		return 1
	}
	return rows
}

func artWidthFor(rows, contentWidth int) int {
	width := asciiart.WidthFor(rows)

	if width > 64 {
		width = 64
	}
	if width > contentWidth-6 {
		width = contentWidth - 6
	}
	if width < 8 {
		return 0 // too narrow for a picture worth drawing, so nothing is drawn
		// The command that fetches and draws the cover for the track playing ...
		// The width the cover should be drawn at on the current screen: the p...
		// The rows the cover takes: the real image's own shape when the termi...
	}
	return width
}

func (m model) wantArt() tea.Cmd {
	return artCmd(m.track, m.artWidth(), m.artRows())
}

func (m model) artWidth() int {
	if !m.showPlayer() {
		return 0
	}
	return artWidthFor(m.sidebarArtRows(), m.playerWidth()+2)
}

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
	// The top left cell of the real image: the art's origin, moved right ...
	row = titleHeight + 3

	return col, row, true
}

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
// The drawn fallback, one copy per width it has been drawn at. The sc...
// The fallback cover drawn to the given width, or nothing at all when...
//
//go:embed assets/cover.jpg
var coverJPG []byte

var cover = struct {
	sync.Mutex
	byWidth map[int]string
}{byWidth: map[int]string{}}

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
	// The cover of the track playing, drawn as text, or the empty string ...
	// The typing screen. The same box for a name and for a number; the pr...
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

func (m model) trackArt() string {
	if m.art == "" {
		return ""
	}
	if m.artKey != artKey(m.track, m.artWidth()) {
		return ""
	}
	return m.art
}

func (m model) drawSearch() string {
	prompt := "Search YouTube for: "
	if m.askingCount {
		prompt = "How many tracks? "
	}

	var builder strings.Builder
	builder.WriteString(fg(titleTextStyle, prompt) + "\n\n")
	if m.askingCount {
		builder.WriteString("  " + fg(cursorStyle, m.searchInput) + "▌\n\n")
	} else {
		builder.WriteString("  " + m.searchField("song:  ", m.searchInput, m.searchFocus == 0) + "\n")
		builder.WriteString("  " + m.searchField("artist:", m.searchArtist, m.searchFocus == 1) + fg(dimStyle, " optional") + "\n\n")
	}

	// while the search is out, show that something is happening
	if m.searching {
		builder.WriteString("  " + spinFrame(m.spin) + " Searching...\n")
	} else if m.askingCount {
		builder.WriteString(fg(dimStyle, "enter confirm, backspace erase, esc back") + "\n")
	} else {
		builder.WriteString(fg(dimStyle, "enter confirm, tab song/artist, backspace erase, esc back") + "\n")
	}

	return m.frame(builder.String())
}

// One search field, with the cursor when it has the focus.
func (m model) searchField(label, value string, focused bool) string {
	if focused {
		return fg(dimStyle, label+" ") + fg(cursorStyle, value) + "▌"
	}
	return fg(dimStyle, label+" ") + value
}

// The busy animation.
// The frame for a given tick count. The remainder keeps it inside the...
var spinFrames = []string{"|", "/", "-", "\\"}

func spinFrame(n int) string {
	return spinFrames[n%len(spinFrames)]
}

// The heading for whichever list is showing.
// Only the rows near the cursor are drawn. The history can be hundred...
// Clipped before it is coloured, never after: clipping a coloured string
// A count, so it is obvious the list continues past the bottom. Only ...
// How many list rows fit. The box spends five lines on the padding, t...
// Picks the range of rows to draw, keeping the cursor inside it.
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
	var builder strings.Builder
	builder.WriteString(fg(titleTextStyle, m.itemsTitle()) + "\n\n")

	start, count := listWindow(len(m.items), m.itemCursor, m.listRows())

	for i := 0; i < count; i++ {
		it := m.items[start+i]

		title := clip(it.title, m.contentWidth()-6)

		marker := "  "
		if start+i == m.itemCursor {
			marker = fg(cursorStyle, "▸ ")
			title = fg(cursorStyle, title)
		}
		builder.WriteString(marker + title + "\n")
	}

	if len(m.items) > count {
		builder.WriteString("\n")
		builder.WriteString(fg(dimStyle, fmt.Sprintf("  showing %d-%d of %d",
			start+1, start+count, len(m.items))) + "\n")
	}

	builder.WriteString("\n" + fg(dimStyle, "up/down move, enter play, e add to queue, esc back") + "\n")

	return m.frame(builder.String())
}

func (m model) listRows() int {
	visibleRows := m.drawRows() - 7
	if visibleRows < 1 {
		return 1
	}
	return visibleRows
}

func listWindow(total, cursor, max int) (start, rows int) {
	if total <= max {
		return 0, total
	}

	// start half a screen above the cursor, so it sits near the middle
	// The full screen for a track that is playing. The bar along the bott...
	// the loading screen is a different box, so a slow track says plainly...
	// This screen is the cover and where the track came from. The keys, t...
	// How many lines the queue column spends on the tracks still to come:...
	start = cursor - max/2
	if start < 0 {
		start = 0
	}
	if start > total-max {
		start = total - max
	}
	return start, max
}

func (m model) drawPlayer() string {

	if m.loading {
		var builder strings.Builder
		builder.WriteString(fg(titleTextStyle, "Loading "+m.track.Title) + "\n\n")
		return m.frame(builder.String())
	}

	var builder strings.Builder

	builder.WriteString(fg(titleTextStyle, clip("♪ "+m.track.name(), m.contentWidth()-6)) + "\n")
	builder.WriteString(fg(dimStyle, clip(m.metaLine(), m.contentWidth()-6)) + "\n")
	builder.WriteString(fg(dimStyle, clip(m.subtitle(), m.contentWidth()-6)) + "\n\n")

	builder.WriteString(m.drawQueue(m.contentWidth()-6) + "\n")

	return m.frame(builder.String())
}

func (m model) queueRows() int {
	if len(m.queue) <= 1 {
		return 0
	}
	remaining := len(m.queue) - 1 // the one playing is not in this list
	// Whatever has gone wrong and is still true: the last failure, which ...
	// How many lines errors() will draw: a blank line and the message, so...
	// The second line of the player: the youtube link for a stream, and t...
	// The line under the title: who made it, what it is on, what it sound...
	// The meta line without the artist, for a screen that already printed...
	// The line of keys under the progress bar.
	// A line of text picked to suit the hour, so the first screen says so...
	if remaining > 5 {
		remaining = 5
	}
	return remaining + 2
}

func (m model) errors() string {
	if m.lastError == "" {
		return ""
	}
	return "\n" + fg(errorStyle, clip(m.lastError, m.contentWidth()-4))
}

func (m model) errorRows() int {
	if m.lastError == "" {
		return 0
	}
	return 2
}

func (m model) subtitle() string {
	if m.track.Stream {
		return m.track.PageURL
	}
	return m.track.Filename
}

func (m model) metaLine() string {
	return m.metaLineWith(true)
}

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

func (m model) keyHints() string {
	return fmt.Sprintf("← → seek   a prev   d next   p pause   s shuffle %s   r repeat %s   l lyrics   q back",
		onOff(m.opts.shuffle), onOff(m.opts.repeat))
}

func tracksToItems(tracks []Track) []item {
	items := make([]item, 0, len(tracks))
	for _, track := range tracks {
		items = append(items, item{title: track.Title, track: track})
	}
	return items
}

func timeMsg() string {
	return timeMsgFor(time.Now().Hour())
}

// The greeting for a given hour, picked at random out of that hour's lines.
// Every line that suits a given hour, so a test can check a greeting ...
func timeMsgFor(hour int) string {
	pool := greetingPool(hour)
	return pool[rand.Intn(len(pool))]
}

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
func clock(duration time.Duration) string {
	if duration < 0 {
		duration = 0
	}
	seconds := int(duration.Seconds())
	if hours := seconds / 3600; hours > 0 {
		return fmt.Sprintf("%d:%02d:%02d", hours, seconds/60%60, seconds%60)
	}
	return fmt.Sprintf("%d:%02d", seconds/60, seconds%60)
}

// Whether a switch is on, in as few characters as possible.
// Marks the volume as silent, because the volume number stays where i...
// The progress bar, with a pacman at the playback position. The pacma...
func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func muted(b bool) string {
	if b {
		return " (muted)"
	}
	return ""
}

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
			// The part of the queue to show, at most max entries, with the track ...
			// Shortens s until it is n columns wide, ending in an ellipsis when i...
		}
	}
	return string(bar)
}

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
	var builder strings.Builder
	builder.WriteString(fg(titleTextStyle, "Lyrics") + "\n\n")
	switch {
	case m.lyricsLoading:
		builder.WriteString("	" + spinFrame(m.spin) + fg(dimStyle, " looking for lyrics...") + "\n")
	case m.lyricsFailed:
		builder.WriteString(fg(dimStyle, "	could not reach lrclib.net") + "\n")
	case m.lyrics.Instrumental:
		builder.WriteString(fg(dimStyle, "	instrumental track mate, whatchu looking for") + "\n")
	case len(m.lyrics.Synced) > 0:
		builder.WriteString(m.syncedLines() + "\n")
	case strings.TrimSpace(m.lyrics.Plain) != "":
		builder.WriteString(m.plainLines() + "\n")
	default:
		// looked up and got nothing , answer = none
		// The timed lines, with the one being sung picked out. It follows the...
		// Where the timed block starts when it is following the music: the li...
		builder.WriteString(fg(dimStyle, "	no lyrics for this track") + "\n")

	}
	hint := "l or esc back"
	if len(m.lyrics.Synced) > 0 {
		hint += " · +/- timing · r reset"
	}
	builder.WriteString("\n" + fg(dimStyle, hint) + "\n")
	return m.frame(builder.String())
}

func (m model) syncedLines() string {
	var builder strings.Builder

	at := m.lyricAt()
	start := m.followStart()
	if m.lyricsPinned {
		start = max(0, min(m.lyricsTop, m.lyricsTopLimit()))
	}

	total := len(m.lyrics.Synced)
	for lineIndex := start; lineIndex < total && lineIndex < start+m.lyricsRows(); lineIndex++ {
		text := clip(m.lyrics.Synced[lineIndex].Text, m.contentWidth()-6)
		if lineIndex == at {
			builder.WriteString(fg(cursorStyle, "▸ "+text) + "\n")
			continue
		}
		builder.WriteString("  " + text + "\n")
	}
	return builder.String()
}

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
// Words without timings, as a block. There is nothing to follow, so i...
func (m model) lyricsTopLimit() int {
	total := len(m.lyrics.Synced)
	if total == 0 {
		total = len(strings.Split(m.lyrics.Plain, "\n"))
	}
	return max(0, total-m.lyricsRows())
}

func (m model) plainLines() string {
	var builder strings.Builder

	lines := strings.Split(m.lyrics.Plain, "\n")
	start := 0
	if m.lyricsPinned {
		start = max(0, min(m.lyricsTop, m.lyricsTopLimit()))
	}

	for i := start; i < len(lines) && i < start+m.lyricsRows(); i++ {
		builder.WriteString("  " + clip(lines[i], m.contentWidth()-6) + "\n")
	}
	return builder.String()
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
	visibleRows := m.drawRows() - 4
	if visibleRows < 1 {
		return 1
	}
	return visibleRows
}

// ==================== player.go ====================

// One playable thing, either a local mp3 or a YouTube stream.
type Track struct {
	// The YouTube video id, empty for local files not downloaded from YouTube.
	ID string
	// What we show the user and report to Discord.
	Title string
	// The local mp3 to decode. Empty when Stream is true.
	// The canonical youtube.com/watch?v=... address, stored instead of th...
	Filename string

	PageURL string
	// Play the audio over the network instead of from disk.
	// What the music is, as far as we know: who made it, what it is on, w...
	Stream bool

	Artist string
	// The artist typed in the search box, used only when nothing else names one.
	ArtistHint string
	Album      string
	// The name of the song, which is not always the name of the video.
	// Puts the queue in a random order, in place. Each track is swapped w...
	Song     string
	Genres   []string
	Duration time.Duration
}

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
	// Flips one of the options and says what it became, so the user can s...
}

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
// Older versions kept the database in whichever folder the program wa...
// url and title are only set for streamed tracks. An empty url marks ...
// Brings across a songs.db left in the working directory by an older ...
func openDB() (*sql.DB, error) {
	path, err := dbPath()
	if err != nil {
		return nil, err
	}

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

func adoptLegacyDB(dst string) {
	if _, err := os.Stat(dst); err == nil {
		return // not a first run, so the old one has nothing to teach us
	}

	const legacy = "songs.db"
	data, err := os.ReadFile(legacy)
	if err != nil {
		return // nothing there to adopt, which is the normal case
		// The cover image for a YouTube video, or "" when there is no id to b...
		// The sharper thumbnail addresses, best first. A video does not alway...
		// Records a track in the history, called after it has played rather t...
		// A downloaded mp3's filename turned into something worth showing a h...
		// Looks a name up on YouTube and returns the top few results.
		// yt-dlp might not be installed yet, and installing it takes a while,...
	}

	if err := os.WriteFile(dst, data, 0o644); err != nil {
		log.Printf("move old database: %v", err)
		return
	}
	log.Printf("copied the old database from %s to %s", legacy, dst)
}

func thumbnailURL(id string) string {
	if id == "" {
		return ""
	}
	return "https://i.ytimg.com/vi/" + id + "/hqdefault.jpg"
}

func thumbnailURLs(id string) []string {
	if id == "" {
		return nil
	}
	base := "https://i.ytimg.com/vi/" + id + "/"
	return []string{base + "sddefault.jpg", base + "hqdefault.jpg"}
}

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

func titleFromFilename(filename string) string {
	title := strings.TrimSuffix(filepath.Base(filename), filepath.Ext(filename))
	if id := parseID(filename); id != "" {
		title = strings.TrimSpace(strings.TrimPrefix(title, id))
	}
	return strings.TrimSpace(strings.TrimPrefix(title, "youtube - "))
}

func searchYouTube(db *sql.DB, query string) ([]video, error) {
	if remembered, fresh := cachedSearch(db, query); fresh {
		return remembered, nil
	}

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
		// Saves one YouTube video as an mp3 in the library and returns the tr...
		if remembered, ok := cachedSearch(db, query); ok && len(remembered) > 0 {
			return remembered, nil
		}
		return nil, err
	}

	videos := []video{}
	for _, videoItem := range found {
		if videoItem == nil || videoItem.ID == "" {
			continue
		}
		title := videoItem.ID
		if videoItem.Title != nil {
			title = *videoItem.Title
		}
		videos = append(videos, video{ID: videoItem.ID, Title: title})
		if len(videos) == limit {
			break
		}
	}

	storeSearch(db, query, videos)
	pruneSearchCache(db)

	return videos, nil
}

func downloadVideo(id, title string) (Track, error) {
	ytdlp.MustInstall(context.TODO(), nil)

	pageURL := "https://www.youtube.com/watch?v=" + id

	dir, err := musicDir()
	if err != nil {
		return Track{}, err
	}

	youtubeLimiter.wait()

	result, err := ytdlp.New().
		Retries("3").
		// the embedded client, because the default web client gets the bot check
		// the tags go into the file, so the music carries its own details wit...
		// The bare name, not the path yt-dlp printed: the library can move, t...
		SetWorkDir(dir).
		EmbedMetadata().
		ExtractAudio().
		AudioFormat("mp3").
		Output("%(id)s %(extractor)s - %(title)s.%(ext)s").
		Print("after_move:filepath").
		Run(context.TODO(), pageURL)
	if err != nil {
		return Track{}, err
	}

	filename := lastNonEmptyLine(result.Stdout)
	if filename == "" {
		return Track{}, fmt.Errorf("could not work out where the download went")
	}

	track := Track{ID: id, Title: title, Filename: filepath.Base(filename)}
	track.fillFromTitle()
	return track, nil
}

// One YouTube search result.
// The mp3s in the library folder, as tracks ready to play. The title ...
// just the file name, not the whole path: a path in the database brea...
// The artist is usually only in the title, and the title is all a local
type video struct {
	ID    string
	Title string
}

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

		base := filepath.Base(name)
		track := Track{
			ID:       parseID(base),
			Title:    titleFromFilename(base),
			Filename: base,
		}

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
// The YouTube video id out of a downloaded filename, which yt-dlp wri...
// The final non empty line of s with its whitespace trimmed: yt-dlp r...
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
// What the display is allowed to ask of the player. Exists so the tic...

type audio interface {
	// Point the player at something, paused.
	Start(input string) error

	// What a key press reaches for.
	Play()
	Pause()
	SetVolume(float64)

	// Move playback by a delta.
	// Whether the track is still going, and why it stopped. Err is nil fo...
	// For the progress bar. Length is 0 when nothing could say, which the...
	SeekBy(time.Duration)

	Playing() bool
	Err() error

	Position() time.Duration
	Length() time.Duration

	// Ends the current track but keeps the player for the next one.
	Stop()

	// Only for the end of the program.
	// The audio: a wrapper around libmpv, which opens the sound device it...
	// Guards everything below. The event loop writes these from mpv's own
	// True once the track has run out or broken. The display watches this...
	Close()
}

type player struct {
	handle *mpv.Mpv

	mu sync.Mutex

	ended bool

	// What went wrong, if anything.
	// Where a seek was asked to go, held until mpv's own position catches...
	// When seekTarget stops being believable. A seek on a slow file can take
	// shutting tells the event loop to stop, stopped is closed by that lo...
	// Keeps Close from running twice: destroying an already destroyed han...
	err error

	seekTarget time.Duration

	seekUntil time.Time

	shutting chan struct{}
	stopped  chan struct{}

	closeOnce sync.Once
}

// The one player this program will ever have.
// vo=null because there is no video and the interface draws itself in a
// Enough room to ride out a slow moment without dropping out, and small
// mpv's event loop: runs for the life of the program and takes in the...
// closed on the way out, so Close knows the handle is no longer being...
// -1 means wait here until mpv has an event. Zero would mean "do not ...
// the loop is about to end rather than the next event, which is how the
// the audio is really going now, so a promised seek is either done
// A track that played out reports EOF, one that failed reports ERROR.
// Points mpv at something and leaves it paused, so the caller decides...
// Whether this track is still going. The display combines it with its...
func newPlayer() (audio, error) {
	handle := mpv.New()
	if handle == nil {
		return nil, fmt.Errorf("could not create an mpv instance")
	}

	settings := [][2]string{
		{"vo", "null"},
		{"terminal", "no"},
		{"audio-display", "no"},
		{"idle", "yes"},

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

	playerHandle := &player{
		handle:   handle,
		shutting: make(chan struct{}),
		stopped:  make(chan struct{}),
	}

	go playerHandle.listen()

	return playerHandle, nil
}

func (p *player) listen() {

	defer close(p.stopped)

	for {

		event := p.handle.WaitEvent(-1)

		select {
		case <-p.shutting:
			return
		default:
		}

		switch event.EventID {
		case mpv.EventFileLoaded:

			p.mu.Lock()
			p.seekTarget = 0
			p.seekUntil = time.Time{}
			p.mu.Unlock()
		case mpv.EventEnd:
			end := event.EndFile()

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

func (p *player) Playing() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.ended
}

// What went wrong, or nil for a track that finished or is still going.
// How far into the track playback is, which mpv knows because it is t...
func (p *player) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

func (p *player) Position() time.Duration {
	p.mu.Lock()
	target, until := p.seekTarget, p.seekUntil
	p.mu.Unlock()

	// a seek that has not landed yet is promised as the place it is going
	// How long the whole track is, or 0 when nothing could say. A stream ...
	// Moves playback by delta and promises the display the place it is go...
	// where we are now, read before the lock is taken: a sync.Mutex is not
	if !until.IsZero() && time.Now().Before(until) {
		return target
	}

	seconds, err := p.getFloat("time-pos")
	if err != nil || seconds < 0 {
		return 0
	}
	return time.Duration(seconds * float64(time.Second))
}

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

func (p *player) SeekBy(delta time.Duration) {

	current := p.Position()

	_ = p.handle.Command([]string{"seek", seconds(delta), "relative"})

	// mpv clamps a seek past either end itself, so the promise is only a guess
	// The model's 0 to 1, handed to mpv as its 0 to 100. Nothing is kept ...
	// Ends whatever is playing but keeps the instance, and the open audio...
	// Tears the instance down for good. Only for the end of the program: ...
	p.mu.Lock()
	p.seekTarget = current + delta
	p.seekUntil = time.Now().Add(2 * time.Second)
	p.mu.Unlock()
}

func (p *player) SetVolume(volume float64) {
	_ = p.handle.SetProperty("volume", mpv.FormatDouble, volume*100)
}

func (p *player) Stop() {
	p.mu.Lock()
	p.ended = true
	p.seekTarget = 0
	p.seekUntil = time.Time{}
	p.mu.Unlock()

	_ = p.handle.Command([]string{"stop"})
}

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
// Points the player at a track and leaves it paused, ready for the ca...
// Asks yt-dlp to work out a direct link to the audio of a YouTube vid...
// yt-dlp might not be installed yet, and installing it takes a while,...
// a stream spends from the same budget as a search, so switching to s...
// web_embedded rather than the default web client: YouTube answers the
// A freshly resolved url answers 403 for the first second or two of i...
// The channel is the artist for an official upload, and the auto-gene...
func seconds(d time.Duration) string {
	return fmt.Sprintf("%.3f", d.Seconds())
}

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

func streamURL(pageURL string) (string, trackMeta, error) {
	if pageURL == "" {
		return "", trackMeta{}, fmt.Errorf("this track has no url to play from")
	}

	ytdlp.MustInstall(context.TODO(), nil)

	youtubeLimiter.wait()

	found, _, err := ytdlp.New().
		Retries("3").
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

	time.Sleep(3 * time.Second)

	meta := metaFromInfo(info)
	if meta.Artist == "" {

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
	result, err := db.Exec(`INSERT INTO playlists (name,description) VALUES(?, ?)`, name, description)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

func listPlaylists(db *sql.DB) ([]Playlist, error) {
	rows, err := db.Query(`SELECT id, name, description, created_at FROM playlists ORDER BY id DESC`)
	if err != nil {
		return []Playlist{}, err
	}
	defer rows.Close()

	var playlists []Playlist
	for rows.Next() {
		var playlist Playlist
		if err := rows.Scan(&playlist.ID, &playlist.Name, &playlist.Description, &playlist.CreatedAt); err != nil {
			return nil, err
		}
		playlists = append(playlists, playlist)
	}
	return playlists, rows.Err()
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

	var tracks []Track
	for rows.Next() {
		var (
			track          Track
			streamValue    int64
			genresText     string
			durationMillis int64
		)
		if err := rows.Scan(
			&track.ID, &track.Title, &track.Filename, &track.PageURL, &streamValue,
			&track.Artist, &track.Album, &track.Song, &genresText, &durationMillis,
		); err != nil {
			return nil, err
		}

		track.Stream = streamValue != 0
		if genresText != "" {
			track.Genres = strings.Split(genresText, ",")
		}
		track.Duration = time.Duration(durationMillis) * time.Millisecond

		tracks = append(tracks, track)
	}
	return tracks, rows.Err()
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

func appendTrackToPlaylist(db *sql.DB, playlistID int64, track Track) error {
	var maxPosition sql.NullInt64
	err := db.QueryRow(
		`SELECT MAX(position) FROM playlist_tracks WHERE playlist_id = ?`,
		playlistID,
	).Scan(&maxPosition)
	if err != nil {
		return err
	}

	nextPosition := 0
	if maxPosition.Valid {
		nextPosition = int(maxPosition.Int64) + 1
	}
	return addTrackToPlaylist(db, playlistID, nextPosition, track)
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
// The music's own details: who made it, what it is on, what it sounds...

var titleNoise = regexp.MustCompile(`(?i)\b(official|music video|lyric video|lyrics|visuali[sz]er|remaster(ed)?|4k|full album|explicit)\b`)

// The same words in brackets, which is how they usually arrive.
var titleNoiseInBrackets = regexp.MustCompile(`(?i)\s*[\(\[][^()\[\]]*\b(official|music video|lyric|visuali[sz]er|remaster(ed)?|4k|full album|explicit|hd|hq|audio|video)\b[^()\[\]]*[\)\]]`)

// The separators a title puts between the artist and the song.
// Splits a title into the artist and the song, when the title says.
var titleSeparators = []string{" - ", " – ", " — "}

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
// The artist out of the channel a video came from.
func artistFromTitle(title string) string {
	artist, _ := splitTitle(title)
	return artist
}

func artistFromUploader(uploader string) string {
	uploader = strings.TrimSpace(uploader)
	for _, suffix := range []string{" - Topic", " - topic", " - VEVO", " - vevo"} {
		uploader = strings.TrimSuffix(uploader, suffix)
	}
	return strings.TrimSpace(uploader)
}

// The music's own details, as far as they are known.
// What yt-dlp knows about a track.
type trackMeta struct {
	Artist   string
	Album    string
	Song     string
	Genres   []string
	Duration time.Duration
}

func metaFromInfo(info *ytdlp.ExtractedInfo) trackMeta {
	var meta trackMeta
	if info == nil {
		return meta
	}

	if len(info.Artists) > 0 {
		meta.Artist = info.Artists[0]
	}
	if info.Album != nil {
		meta.Album = *info.Album
	}
	if info.Track != nil {
		meta.Song = *info.Track
	}
	meta.Genres = info.Genres
	if info.Duration != nil && *info.Duration > 0 {
		meta.Duration = time.Duration(*info.Duration * float64(time.Second))
	}

	return meta
}

// Puts the metadata on a track, keeping whatever the track already knew.
// Fills in what the title knows, when nothing else said.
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
	ID     string `json:"id"`
	Title  string `json:"title"`
	Length int    `json:"length"` // in ms
	Video  bool   `json:"video"`  // idek why this , but musicBrainz has it
	// how strongly music brainz associates this genere with entity
	ArtistCredit []mbArtistCredit `json:"artist-credit"`
	Releases     []mbRelease      `json:"releases"`
}

type mbGenre struct {
	Name string `json:"name"`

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
		// Prefers albums, EPs, and singles because compilations and DJ mixes ...
		// Prefers a suitable album, EP, or single, otherwise uses the first a...
		// --- merging the genres ---
		if !found || (r.Length > 0 && delta < bestDelta) {
			best, found, bestDelta = r, true, delta
		}
	}
	return best, found
}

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
			// quoteLucene wraps a term in quotes. Titles contain "+", ":", "-" an...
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
	path := "/ws/2/release-group/" + /* walking out the door with your bags */ // --- resolver ---
		// yt-dlp sometimes puts "(Remastered 2009)" or "(Official Audio)" in the
		url.PathEscape(id) + "?inc=genres&fmt=json"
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

func findGenres(ctx context.Context, db *sql.DB, t Track) ([]string, error) {
	key := lyricsKey(t)
	if cached, ok := cachedGenres(db, key); ok {
		return cached, nil
	}
	query := lyricQueryFromTrack(t)

	query.Song = strings.TrimSpace(titleNoiseInBrackets.ReplaceAllString(query.Song, ""))
	if query.Song == "" || query.Artist == "" {
		return nil, nil
	}
	records, err := searchRecordings(ctx, query.Song, query.Artist)
	if err != nil {
		return nil, err
	}

	rec, ok := pickRecording(records, query.Song, query.Artist, query.Duration)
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
	// i think the issue with current times that our work and fun both are...
	if err != nil {
		return nil, false
	}

	var genres []string
	if err := json.Unmarshal([]byte(payload), &genres); err != nil {
		return nil, false
	}
	return genres, true
}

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
	// i thikn i should start by going out for running in the morining
	if err != nil {
		log.Printf("cache genres %s: %v", t.label(), err)
		return
	}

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
// A contact address, so they know who to find if something goes wrong...
// One request at a time, with a pause between the end of one and the ...
// Store lyrics in the search cache using prefixed keys to avoid confl...
// One record of the search answer: what LRCLIB says about one version...

var (
	lyricsBaseURL = "https://lrclib.net"
	lyricsClient  = &http.Client{Timeout: 15 * time.Second}
)

const lyricsUserAgent = "ektara (https://github.com/korrykatti/ektara)"

var lyricsLimiter = newBurstLimiter(1, 400*time.Millisecond)

const lyricsCachePrefix = "lyrics:"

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
// Lyrics for one track: either the timed lines, or the plain block, a...
// Turns a record into the shape the screen wants. Records that carry ...
type lyricLine struct {
	Time time.Duration
	Text string
}

type lyrics struct {
	Synced       []lyricLine
	Plain        string
	Instrumental bool
}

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
// lyricQueryFromTrack builds the lookup for one track. The song title...
// searchLyrics asks LRCLIB for the versions of a song it knows about....
type lyricQuery struct {
	Song     string
	Artist   string
	Duration time.Duration
}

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

func searchLyrics(ctx context.Context, q lyricQuery) ([]lyricRecord, error) {
	lyricsLimiter.wait()

	form := url.Values{}
	form.Set("track_name", q.Song)
	if q.Artist != "" {
		form.Set("artist_name", q.Artist)
	}
	// Whole seconds are as precise as LRCLIB knows.
	// Everything that is not a list is a problem, including 503, which the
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
// pickRecord picks the candidate to sing along to, or says there is n...
// LRCLIB's own rule, and the only thing that tells the hundred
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

func pickRecord(records []lyricRecord, artist string, duration time.Duration) (lyricRecord, bool) {
	var best lyricRecord
	found, bestArtist := false, false
	for _, r := range records {
		if duration > 0 {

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
	// artistMatches is deliberately loose: the search is fuzzy, and spell...
	// parseLRC reads an LRC file into its lines. LRC is "[mm:ss.xx] line"...
	// A line with a time and no words is a silence in the song, and a
	// Honest as the file may be about its order, the follow-along presume...
	// peelTimestamps takes the bracketed times off the front of one LRC r...
	// parseTimestamp reads one time of an LRC row: minutes, seconds and a...
	return artistMatches(candidate, artist) && !incumbentArtist
}

func artistMatches(r lyricRecord, artist string) bool {
	artist, r.ArtistName = strings.ToLower(strings.TrimSpace(artist)), strings.ToLower(strings.TrimSpace(r.ArtistName))
	if artist == "" || r.ArtistName == "" {
		return false
	}
	return strings.Contains(r.ArtistName, artist) || strings.Contains(artist, r.ArtistName)
}

func parseLRC(raw string) []lyricLine {
	var lines []lyricLine
	for _, row := range strings.Split(raw, "\n") {
		row = strings.TrimRight(row, "\r")

		times, text := peelTimestamps(row)
		if len(times) == 0 {
			continue
		}

		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		for _, track := range times {
			lines = append(lines, lyricLine{Time: track, Text: text})
		}
	}

	sort.SliceStable(lines, func(i, j int) bool { return lines[i].Time < lines[j].Time })
	return lines
}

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

func parseTimestamp(s string) (time.Duration, bool) {
	s = strings.TrimSpace(s)
	// A comma stands in for the dot in some files.
	s = strings.ReplaceAll(s, ",", ".")

	whole, frac, _ := strings.Cut(s, ".")
	parts := strings.Split(whole, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}

	var timeParts [3]int // hours, minutes, seconds
	// fracSeconds turns the text after the dot into a part of one second....
	for i, part := range parts {
		value, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || value < 0 {
			return 0, false
		}
		timeParts[3-len(parts)+i] = value
	}

	at := time.Duration(timeParts[0])*time.Hour +
		time.Duration(timeParts[1])*time.Minute +
		time.Duration(timeParts[2])*time.Second
	return at + time.Duration(fracSeconds(frac)*float64(time.Second)), true
}

func fracSeconds(frac string) float64 {
	if frac == "" {
		return 0
	}
	value, err := strconv.Atoi(frac)
	if err != nil || value < 0 {
		return 0
	}
	if len(frac) < 3 {
		return float64(value) / float64(pow10(len(frac)))
	}
	return float64(value) / 1000
}

// pow10 is ten to the n, for turning a count of digits into its place value.
func pow10(exponent int) int {
	result := 1
	for ; exponent > 0; exponent-- {
		result *= 10
	}
	return result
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
// Cover art: fetch a track's thumbnail and hand it to the terminal, a...

const (
	artTimeout = 5 * time.Second

	// A resize clears the screen, image included, so the paint waits a frame.
	// The banner is drawn from the embedded jpeg by coverArt, so only the...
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
		// loadCover fetches a track's thumbnail, or decodes the embedded bann...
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

func (m model) onArt(art artMsg) (tea.Model, tea.Cmd) {
	want := artKey(m.track, m.artWidth())
	if art.key != want {
		return m, nil
	}

	if art.img != nil {
		m.art = ""
		m.artKey = want
		m.artImage = true
		return m, artPlaceTick()
	}

	m.art = art.art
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
// artImagePlace draws png in a cols by rows box at col,row, leaving t...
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

func artImagePlace(col, row, cols, rows int, png []byte) string {
	data := base64.StdEncoding.EncodeToString(png)

	var builder strings.Builder
	builder.WriteString("\x1b7")
	fmt.Fprintf(&builder, "\x1b[%d;%dH", row+1, col+1)

	for first := true; len(data) > 0; first = false {
		chunkSize := min(len(data), 4096)
		part := data[:chunkSize]
		data = data[chunkSize:]

		more := 0
		if len(data) > 0 {
			more = 1
		}
		if first {
			fmt.Fprintf(&builder, "\x1b_Ga=T,f=100,i=%d,q=2,C=1,z=1,c=%d,r=%d,m=%d;%s\x1b\\",
				artImageID, cols, rows, more, part)
		} else {
			fmt.Fprintf(&builder, "\x1b_Gm=%d;%s\x1b\\", more, part)
		}
	}

	builder.WriteString("\x1b8")
	return builder.String()
}

// ==================== presence.go ====================

// Where the status button points.
const presenceSiteURL = "https://korrykatti.github.io/projects/ektara/"

// How long to wait before trying Discord again after it refused.
// Bounds the liveness check. The same figure the client library uses,...
// One thing the Discord status can be showing. A value rather than ha...
const presenceRetryEvery = 10 * time.Second

const presenceDialTimeout = 2 * time.Second

type discordActivity struct {
	playing bool // false for the status shown when nothing is playing
	// When playback began, not when this was sent, so a status that survi...
	track Track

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

	track := a.track

	largeImage := "playing"
	buttons := []*client.Button{&siteButton}
	if track.ID != "" {
		// already inside the id check, so thumbnailURL cannot answer empty here
		// Everything the presence needs from Discord itself. An interface so the
		// Performs the handshake. Only reached after logout, because the libr...
		largeImage = thumbnailURL(track.ID)
		pageURL := track.PageURL
		if pageURL == "" {
			pageURL = "https://www.youtube.com/watch?v=" + track.ID
		}
		buttons = append(buttons, &client.Button{
			Label: "Watch on YouTube",
			Url:   pageURL,
		})
	}

	return client.Activity{
		State:      "Listening to music",
		Details:    track.Title,
		LargeImage: largeImage,
		LargeText:  track.Title,
		SmallImage: "ektara",
		SmallText:  "Ektara",
		Timestamps: &client.Timestamps{
			Start: &a.start,
		},
		Buttons: buttons,
	}
}

type discord interface {
	login(appID string) error

	// Clears the library's belief that it is connected.
	logout()

	// Whether Discord is still listening on its socket.
	alive() bool

	// Hands over one status.
	send(client.Activity) error
}

// Discord, as the client library actually reaches it.
// 2 means listening to
// Whether Discord is still listening on its socket. The client cannot...
type realDiscord struct{}

func (realDiscord) login(appID string) error { return client.Login(appID) }

func (realDiscord) logout() { client.Logout() }

func (realDiscord) alive() bool { return discordAlive() }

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
	// The Discord connection, and what we last asked it to show.
	// Guards everything below, and is held across the send as well as aro...
	// Whether we believe the handshake is in place. A belief rather than ...
	// What the next successful send should carry, so a reconnect with not...
	conn.Close()
	return true
}

type presence struct {
	d     discord
	appID string

	mu sync.Mutex

	connected bool

	wanted discordActivity

	// When to try again. The zero value means never tried, so try at once.
	// Records that a failure has already been logged, so a Discord that s...
	retryAt time.Time

	complained bool
}

// One for the given application. Does not connect: the first set does that.
// Performs the handshake and reports whether it worked.
// The whole connection story: make sure there is a live connection, t...
// The handshake succeeded, but the far end can still have gone away s...
// The return value is checked anyway, even though it is always nil, b...
// Records what should be showing and puts it to Discord, reconnecting...
func newPresence(appID string) *presence {
	return &presence{d: realDiscord{}, appID: appID}
}

func (p *presence) connect() error {
	p.d.logout()
	return p.d.login(p.appID)
}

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

	if !p.d.alive() {
		p.connected = false
		p.retryAt = time.Now().Add(presenceRetryEvery)
		return
	}

	if err := p.d.send(p.wanted.activity()); err != nil {
		p.connected = false
		p.retryAt = time.Now().Add(presenceRetryEvery)
		log.Printf("update Discord activity: %v", err)
	}
}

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
// Asks Discord again, but only when that is worth doing.
func (p *presence) hideCmd() tea.Cmd {
	return func() tea.Msg {
		p.set(discordActivity{})
		return nil
	}
}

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
// Search results are remembered, so searching twice does not ask YouT...
// How long an answer is kept before being thrown away. Much longer th...

const searchCacheFreshFor = 7 * 24 * time.Hour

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
// The remembered answer for a query, and whether it was fresh enough ...
// Remembers an answer. Errors are logged and otherwise ignored: a sea...
func normaliseQuery(query string) string {
	return strings.ToLower(strings.TrimSpace(query))
}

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
// Paces requests to YouTube without getting in the way of normal list...

type burstLimiter struct {
	// Guards the whole bucket; wait is called from background commands.
	// How many requests can be made right now, and as many as it will eve...
	mu sync.Mutex

	tokens   float64
	capacity float64

	// How long it takes to earn one whole request.
	// When the bucket was last looked at. Set into the future while a cal...
	// Swapped out in the tests, so one can run a minute of waiting without a
	// Lets capacity requests straight through, then earns one more every ...
	refill time.Duration

	last time.Time

	now   func() time.Time
	sleep func(time.Duration)
}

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
// Credit whatever has been earned since the last look. A negative ela...
// Empty, so this caller has to wait. last jumps forward by the length...
// Shared by every request the program makes to YouTube, so a search a...
func (l *burstLimiter) wait() {
	l.mu.Lock()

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

	missed := 1 - l.tokens
	shortfall := time.Duration(missed * float64(l.refill))
	l.last = now.Add(shortfall)
	l.tokens = 0
	l.mu.Unlock()

	l.sleep(shortfall)
}

var youtubeLimiter = newBurstLimiter(10, 5*time.Second)

// ==================== sgr.go ====================
// A small model of what a terminal does with colour codes, so a test ...
// The colour state part way through a line: the codes in force, or ""...
// Reads one escape sequence's worth of codes and returns the new state.

type sgrState struct {
	fg, bg string
}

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
