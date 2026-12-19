package main

import (
	"strings"
	"testing"
)

func TestLoadConfig(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

	cfg, err := loadConfig(env(map[string]string{"SHELF_CATEGORIES": " /comics/marvel/ :: manga "}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(cfg.categories, "|") != "comics/marvel|manga" {
		t.Errorf("categories %q", cfg.categories)
	}
	if cfg.root != "/library" || cfg.dataDir != "/data" || cfg.listen != ":25600" || cfg.cacheMax != 2048<<20 ||
		cfg.credentials != "/data/credentials" || cfg.cacheDir != "/data/cache" || cfg.seriesDir != "/data/series" ||
		cfg.infoFile != "/data/chapters.json" {
		t.Errorf("defaults: %+v", cfg)
	}

	cfg, err = loadConfig(env(map[string]string{
		"SHELF_CATEGORIES": "c", "SHELF_LISTEN": "127.0.0.1:1", "SHELF_CACHE_MAX_MB": "5", "SHELF_AUTH": "OFF",
	}))
	if err != nil || cfg.listen != "127.0.0.1:1" || cfg.cacheMax != 5<<20 || cfg.credentials != "" {
		t.Errorf("set: %+v, %v", cfg, err)
	}

	for name, m := range map[string]map[string]string{
		"no categories":      {"SHELF_CATEGORIES": " : / "},
		"cache 0":            {"SHELF_CATEGORIES": "c", "SHELF_CACHE_MAX_MB": "0"},
		"cache not number":   {"SHELF_CATEGORIES": "c", "SHELF_CACHE_MAX_MB": "1GB"},
		"cache overflowing":  {"SHELF_CATEGORIES": "c", "SHELF_CACHE_MAX_MB": "8796093022208"},
		"auth unknown":       {"SHELF_CATEGORIES": "c", "SHELF_AUTH": "false"},
		"ignore no category": {"SHELF_CATEGORIES": "comics-old/x", "SHELF_IGNORE_CHAPTER_METADATA": "comics"},
		"ignore inside one":  {"SHELF_CATEGORIES": "comics", "SHELF_IGNORE_CHAPTER_METADATA": "comics/marvel"},
	} {
		if _, err := loadConfig(env(m)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestIgnoreChapterMetaConfig(t *testing.T) {
	cfg, err := loadConfig(func(k string) string {
		return map[string]string{
			"SHELF_CATEGORIES":              "comics/marvel:comics/dc:comics-old:manga",
			"SHELF_IGNORE_CHAPTER_METADATA": " /comics/ : manga ",
		}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	for cat, want := range map[string]bool{"comics/marvel": true, "comics/dc": true, "comics-old": false, "manga": true} {
		if got := cfg.chapterMetaIgnored(cat); got != want {
			t.Errorf("%s: ignored = %v, want %v", cat, got, want)
		}
	}
}
