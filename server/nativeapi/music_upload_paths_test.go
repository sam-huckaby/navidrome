package nativeapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/tests"
	"github.com/sirupsen/logrus"
)

func TestMusicUploadPaths(t *testing.T) {
	for _, raw := range []string{"../outside.mp3", "album/../outside.mp3", "/outside.mp3", "album\\song.mp3", "album//song.mp3"} {
		if _, err := validUploadPath(raw); err == nil {
			t.Errorf("unsafe path %q was accepted", raw)
		}
	}
	if _, err := validUploadPath("Album/Disc 1/song.mp3"); err != nil {
		t.Fatal(err)
	}
	if safe, err := safeMusicComponent("AC/DC"); err != nil || safe != "AC-DC" {
		t.Fatalf("unexpected directory name %q, %v", safe, err)
	}

	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "Artist")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := ensureUploadDirectory(root, "Artist", "Album"); err == nil {
		t.Fatal("an upload followed a symlink out of the library")
	}
}

func TestSafeMusicComponents(t *testing.T) {
	for input, want := range map[string]string{
		"*NSYNC": "-NSYNC", `Album: <One>?`: "Album- -One--",
		`track*one?.mp3`: "track-one-.mp3", "CON.txt": "-CON.txt",
		"name\x01. ": "name-", "Beyoncé & Co.": "Beyoncé & Co",
	} {
		got, err := safeMusicComponent(input)
		if err != nil || got != want {
			t.Errorf("safeMusicComponent(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
}

func TestMusicImportDestinationsAndFailure(t *testing.T) {
	oldData := conf.Server.DataFolder
	conf.Server.DataFolder = conf.NewDir(t.TempDir())
	t.Cleanup(func() { conf.Server.DataFolder = oldData })
	library := t.TempDir()
	repo := &tests.MockLibraryRepo{Data: map[int]model.Library{1: {ID: 1, Path: library}}}
	api := &Router{ds: &tests.MockDataStore{MockedLibrary: repo}}
	id := uuid.NewString()
	dir, _ := sessionDir(id)
	if err := os.MkdirAll(filepath.Join(dir, "files", "batch"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "session.json"), []byte(`{"libraryId":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	audio, err := os.ReadFile("../../tests/fixtures/test.mp3")
	if err != nil {
		t.Fatal(err)
	}
	tracks := []uploadedTrack{
		{Path: "batch/one*.mp3", Title: "One", Artist: "*NSYNC", Album: "Album?"},
		{Path: "batch/two.mp3", Title: "Two", Artist: "Artist", Album: "Other: Album"},
	}
	for _, track := range tracks {
		if err := os.WriteFile(filepath.Join(dir, "files", filepath.FromSlash(track.Path)), audio, 0600); err != nil {
			t.Fatal(err)
		}
	}
	body, _ := json.Marshal(importRequest{Tracks: tracks})
	router := chi.NewRouter()
	router.Post("/{id}/import", api.importMusicUpload)
	request := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/"+id+"/import", bytes.NewReader(body)))
		return w
	}
	// A regular file where an album directory belongs forces a deterministic failure.
	if err := os.WriteFile(filepath.Join(library, "-NSYNC"), []byte("block"), 0600); err != nil {
		t.Fatal(err)
	}
	oldLevel := logrus.GetLevel()
	log.SetLevel(log.LevelInfo)
	t.Cleanup(func() { log.SetLevel(log.Level(oldLevel)) })
	_, events, unsubscribe := log.Subscribe(0)
	defer unsubscribe()
	w := request()
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "cannot prepare library directory") {
		t.Fatalf("failure response: %d %s", w.Code, w.Body.String())
	}
	select {
	case event := <-events:
		if !strings.Contains(event.Message, "Music upload import failed") || !strings.Contains(event.Message, "-NSYNC") || !strings.Contains(event.Message, "one*.mp3") {
			t.Fatalf("missing failure context in log: %s", event.Message)
		}
	default:
		t.Fatal("missing import failure log")
	}
	if err := os.Remove(filepath.Join(library, "-NSYNC")); err != nil {
		t.Fatal(err)
	}
	w = request()
	if w.Code != http.StatusOK {
		t.Fatalf("import response: %d %s", w.Code, w.Body.String())
	}
	for _, dest := range []string{"-NSYNC/Album-/one-.mp3", "Artist/Other- Album/two.mp3"} {
		if _, err := os.Stat(filepath.Join(library, filepath.FromSlash(dest))); err != nil {
			t.Errorf("missing %s: %v", dest, err)
		}
	}
}

func TestPublishUploadFile(t *testing.T) {
	dir := t.TempDir()
	tmp := filepath.Join(dir, ".music-upload")
	dest := filepath.Join(dir, "track.mp3")
	if err := os.WriteFile(tmp, []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}

	alreadyExists, err := publishUploadFileWithLink(tmp, dest, func(_, _ string) error {
		return errors.New("hard links unsupported")
	})
	if err != nil || alreadyExists {
		t.Fatalf("publishUploadFile() = (%v, %v), want (false, nil)", alreadyExists, err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || string(got) != "audio" {
		t.Fatalf("published file = %q, %v", got, err)
	}

	alreadyExists, err = publishUploadFile(tmp, dest)
	if err != nil || !alreadyExists {
		t.Fatalf("duplicate publish = (%v, %v), want (true, nil)", alreadyExists, err)
	}
}

func TestMusicUploadCompanionAssignment(t *testing.T) {
	files := []string{"A/Album/cover.jpg", "A/Album/Disc 1/one.mp3", "A/Album/Disc 2/two.mp3"}
	assignments := map[string]uploadedTrack{
		files[1]: {Album: "Album", AlbumArtist: "A"},
		files[2]: {Album: "Album", AlbumArtist: "A"},
	}
	if got := assignUploadCompanions(files, assignments)[files[0]]; got.Album != "Album" {
		t.Errorf("cover not assigned to tracks in disc folders: %+v", got)
	}
	assignments[files[2]] = uploadedTrack{Album: "Another Album", AlbumArtist: "A"}
	if _, ok := assignUploadCompanions(files, assignments)[files[0]]; ok {
		t.Fatal("ambiguous cover assigned to the wrong album")
	}
}

func TestMusicUploadCompilationAcrossDiscs(t *testing.T) {
	if uploadDiscFolder("Album/Disc 1/01.mp3") != "Disc 1" || uploadDiscFolder("Album/Disc 2/01.mp3") != "Disc 2" {
		t.Fatal("disc folders were not preserved with their track filenames")
	}
	tracks := []uploadedTrack{
		{Path: "Collection/Disc 1/one.mp3", Album: "Collection", Artist: "Artist One"},
		{Path: "Collection/Disc 2/two.mp3", Album: "Collection", Artist: "Artist Two"},
	}
	groupCompilations(tracks)
	for _, track := range tracks {
		if track.AlbumArtist != "Various Artists" {
			t.Fatalf("expected compilation artist for %s, got %q", track.Path, track.AlbumArtist)
		}
	}
}
