package catalog

import (
	"encoding/json"
	"strings"
	"testing"
)

func strPtr(s string) *string {
	return &s
}

func TestRankOf(t *testing.T) {
	vlc := Entry{
		ID:         "vlc",
		Version:    "3.0.24",
		Name:       strPtr("VLC media player"),
		Summary:    strPtr("Plays video and audio files"),
		Entrypoint: []string{"vlc.exe"},
		Cmd:        []string{"--no-video-title-show"},
	}

	if r, ok := RankOf(vlc, []string{"vlc"}); !ok || r != 0 {
		t.Errorf("RankOf vlc = (%d, %v), want (0, true)", r, ok)
	}

	if r, ok := RankOf(vlc, []string{"MEDIA", "player"}); !ok || r != 0 {
		t.Errorf("RankOf MEDIA player = (%d, %v), want (0, true)", r, ok)
	}

	if r, ok := RankOf(vlc, []string{"vlc", "audio"}); !ok || r != 1 {
		t.Errorf("RankOf vlc audio = (%d, %v), want (1, true)", r, ok)
	}

	if _, ok := RankOf(vlc, []string{"vlc", "pdf"}); ok {
		t.Errorf("expected no match for vlc pdf")
	}

	if r, ok := RankOf(vlc, []string{}); !ok || r != 0 {
		t.Errorf("RankOf empty = (%d, %v), want (0, true)", r, ok)
	}

	if d := vlc.Describe(); d != "VLC media player: Plays video and audio files" {
		t.Errorf("Describe = %q", d)
	}

	zig := Entry{
		ID:         "zig",
		Version:    "0.16.0",
		Entrypoint: []string{"zig.exe"},
	}
	if d := zig.Describe(); d != "entrypoint: zig.exe" {
		t.Errorf("Describe = %q", d)
	}
}

func TestCatalogJSONRoundTrip(t *testing.T) {
	entry := Entry{
		ID:         "zig",
		Version:    "0.16.0",
		Manifest:   "sha256:" + strings.Repeat("a", 64),
		Download:   88,
		Entrypoint: []string{"zig.exe"},
	}
	cat := Catalog{
		Registry: "ghcr.io/quasidock",
		Apps:     []Entry{entry},
	}

	data, err := json.Marshal(cat)
	if err != nil {
		t.Fatal(err)
	}

	jsonStr := string(data)
	if strings.Contains(jsonStr, `"name"`) {
		t.Errorf("expected name to be omitted, got %s", jsonStr)
	}
	if !strings.Contains(jsonStr, `"registry":"ghcr.io/quasidock"`) {
		t.Errorf("expected registry to be present, got %s", jsonStr)
	}

	var back Catalog
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}

	if len(back.Apps) != 1 || back.Apps[0].ID != "zig" || back.Apps[0].Download != 88 {
		t.Errorf("unexpected unmarshaled back: %+v", back)
	}
}

func TestMultiVersionCatalogEntryAndSearch(t *testing.T) {
	dCLI := "sha256:" + strings.Repeat("a", 64)
	dFPM := "sha256:" + strings.Repeat("b", 64)
	entry := EntryFromVersions("php", []VersionEntry{
		{
			Stream:   "8.5-cli",
			Version:  "8.5.13",
			Tags:     []string{"8.5.13", "8.5.13-cli", "8.5-cli", "cli", "latest"},
			Manifest: dCLI,
			Download: 4000,
			Default:  true,
			Name:     strPtr("PHP CLI"),
			Summary:  strPtr("PHP 8.5 CLI"),
		},
		{
			Stream:   "8.5-fpm",
			Version:  "8.5.13-fpm",
			Tags:     []string{"8.5.13-fpm", "8.5-fpm", "fpm"},
			Manifest: dFPM,
			Download: 4200,
			Name:     strPtr("PHP FPM"),
			Summary:  strPtr("FastCGI Process Manager"),
		},
	}, strPtr("https://www.php.net/"), strPtr("PHP-3.01"))

	if entry.Version != "8.5.13" || entry.Manifest != dCLI || len(entry.Versions) != 2 {
		t.Fatalf("unexpected headline entry: %+v", entry)
	}
	if rank, ok := RankOf(entry, []string{"fpm"}); !ok || rank != 0 {
		t.Fatalf("RankOf fpm = (%d, %v), want (0, true)", rank, ok)
	}
	if rank, ok := RankOf(entry, []string{"fastcgi"}); !ok || rank != 1 {
		t.Fatalf("RankOf fastcgi = (%d, %v), want (1, true)", rank, ok)
	}

	// Verify older v1 catalog readers still unmarshal cleanly.
	raw, err := json.Marshal(Catalog{Registry: "ghcr.io/quasidock/quasidock", Apps: []Entry{entry}})
	if err != nil {
		t.Fatal(err)
	}
	var legacy struct {
		Registry string `json:"registry"`
		Apps     []struct {
			ID       string `json:"id"`
			Version  string `json:"version"`
			Manifest string `json:"manifest"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(raw, &legacy); err != nil {
		t.Fatalf("legacy unmarshal: %v", err)
	}
	if len(legacy.Apps) != 1 || legacy.Apps[0].ID != "php" || legacy.Apps[0].Version != "8.5.13" || legacy.Apps[0].Manifest != dCLI {
		t.Fatalf("unexpected legacy view: %+v", legacy)
	}
}
