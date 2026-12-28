package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fine = `{"title": "Home", "servers": [{"name": "north", "address": "http://192.0.2.10:7481", "key_id": "dashboard", "key_file": "north"}],
	"metrics": {"url": "http://192.0.2.10:8428"}}`

func TestSettings(t *testing.T) {
	known, err := parse([]byte(fine))
	if err != nil || known.Title != "Home" || known.EverySeconds != 5 || known.Metrics.Label != "instance" {
		t.Fatalf("%+v %v", known, err)
	}
	for change, want := range map[[2]string]string{
		{`"title"`, `"titel"`}:                                                                   "titel",
		{`"north", "address"`, `"North", "address"`}:                                             "name",
		{`http://192.0.2.10:7481`, `192.0.2.10:7481`}:                                            "address",
		{`http://192.0.2.10:7481`, `file:///etc/passwd`}:                                         "address",
		{`"key_id": "dashboard", `, ``}:                                                          "key_id",
		{`"title": "Home"`, `"every_seconds": 0`}:                                                "every_seconds",
		{`"url": "http://192.0.2.10:8428"`, `"url": ""`}:                                         "metrics: url",
		{`"title": "Home"`, `"logs": {"url": "x"}`}:                                              "logs: url",
		{`"title": "Home"`, `"logs": {"url": "http://a", "file_field": "a b"}`}:                  "a b",
		{`"title": "Home"`, `"alerts": {"url": ""}`}:                                             "alerts: url",
		{`"title": "Home"`, `"address": "servers.example.com"`}:                                  "address",
		{`:8428"`, `:8428", "label": "a\"b"`}:                                                    "label",
		{`"servers": [{`, `"servers": [], "x": [{`}:                                              "x",
		{`}],`, `}, {"name": "north", "address": "http://a", "key_id": "a", "key_file": "a"}],`}: "twice",
	} {
		if _, err := parse([]byte(strings.Replace(fine, change[0], change[1], 1))); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", change[1], err)
		}
	}
	if _, err := parse([]byte(`{"servers": []}`)); err == nil {
		t.Error("no servers")
	}
}

func TestKeys(t *testing.T) {
	dir := t.TempDir()
	known, _ := parse([]byte(fine))
	if _, err := known.sources(dir); err == nil {
		t.Error("a key that is not there")
	}
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	for content, works := range map[string]bool{base64.StdEncoding.EncodeToString(key) + "\n": true, "secret": false, "": false} {
		if err := os.WriteFile(filepath.Join(dir, "north"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		servers, err := known.sources(dir)
		if works != (err == nil) || works && servers[0].Name != "north" {
			t.Errorf("%v %v", servers, err)
		}
		if err != nil && content != "" && strings.Contains(err.Error(), content) {
			t.Error("the error shows the key")
		}
	}
}
