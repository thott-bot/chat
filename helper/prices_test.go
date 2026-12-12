package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestFormatPricesLuaAndRefreshETag(t *testing.T) {
	hits := 0
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/prices/v1/us/pvp/alliance.json" {
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
			}
			if r.Header.Get("Authorization") != "Bearer tok-prices" {
				return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
			}
			hits++
			if r.Header.Get("If-None-Match") == `"2026-12-09T18:00:00Z"` {
				return &http.Response{StatusCode: http.StatusNotModified, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
			}
			hdr := http.Header{}
			hdr.Set("ETag", `"2026-12-09T18:00:00Z"`)
			body := `{"v":1,"market":"us/pvp/alliance","asOf":"2026-12-09T18:00:00Z","items":{"13468":[450000,480000,510000,14],"10940":[1200,1300,1250,420]}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: hdr}, nil
		}),
	}

	wowDir := t.TempDir()
	addonDir := filepath.Join(wowDir, "Interface", "AddOns", "thott-bot-chat")
	if err := os.MkdirAll(addonDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var savedMarket string
	acct := &accountStore{path: filepath.Join(t.TempDir(), "account.json")}
	p := newPriceSyncer(acct, "", func(m string) { savedMarket = m })
	p.baseURL = "https://mcp.thott.bot"
	p.client = client
	p.setWowDir(wowDir)
	p.setMarket("us/normal/alliance", false)
	p.setMarket("us/pvp/alliance", true)
	// Non-authoritative hint must not overwrite authoritative market from /sync.
	p.setMarket("us/normal/alliance", false)

	// Signed-out account must not fetch auction prices.
	if p.refresh(context.Background()) || hits != 0 {
		t.Fatalf("signed-out refresh should not hit server (hits=%d)", hits)
	}
	acct.token = &accountToken{AccessToken: "tok-prices"}

	if savedMarket != "us/pvp/alliance" {
		t.Fatalf("savedMarket = %q, want us/pvp/alliance", savedMarket)
	}
	if !p.refresh(context.Background()) {
		t.Fatal("first refresh should write PricesData.lua")
	}
	data, err := os.ReadFile(filepath.Join(addonDir, "PricesData.lua"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(data)
	if !strings.Contains(src, "p[10940]={1200,1300,1250,420}") || !strings.Contains(src, "p[13468]={450000,480000,510000,14}") {
		t.Fatalf("unexpected PricesData.lua:\n%s", src)
	}
	if !strings.Contains(src, `thott_bot_prices={m="us/pvp/alliance",t="2026-12-09T18:00:00Z",p=p}`) {
		t.Fatalf("missing footer in PricesData.lua:\n%s", src)
	}
	// Second refresh hits 304 and skips disk write.
	if p.refresh(context.Background()) {
		t.Fatal("second refresh should get 304 Not Modified")
	}
	if hits != 2 {
		t.Fatalf("hits = %d, want 2", hits)
	}
}

func TestInferMarketFromSnapshot(t *testing.T) {
	if got := inferMarketFromSnapshot(syncSnapshot{Region: "us", Faction: "Alliance"}); got != "us/normal/alliance" {
		t.Fatalf("got %q", got)
	}
	if got := inferMarketFromSnapshot(syncSnapshot{Region: "eu", Faction: "Horde", Hardcore: true}); got != "eu/hardcore/horde" {
		t.Fatalf("got %q", got)
	}
	if got := inferMarketFromSnapshot(syncSnapshot{Region: "us", Faction: "Horde", Realm: "PvP"}); got != "us/pvp/horde" {
		t.Fatalf("got %q", got)
	}
}

func TestFormatPricesLuaOver500ItemsLoadsInLua(t *testing.T) {
	items := make(map[string][4]int, 505)
	for i := 1; i <= 505; i++ {
		items[strconv.Itoa(i)] = [4]int{i * 100, i * 110, i * 120, i}
	}
	luaBytes := formatPricesLua(pricePack{
		V:      1,
		Market: "us/pvp/horde",
		AsOf:   "2026-12-10T18:00:00Z",
		Items:  items,
	})
	if !strings.Contains(string(luaBytes), "end)();\n(function()") {
		t.Fatal("expected semicolon between chunked closures so Lua 5.1/5.5 parses >500 items")
	}
	if luaBin, err := exec.LookPath("lua"); err == nil {
		p := filepath.Join(t.TempDir(), "PricesData.lua")
		if err := os.WriteFile(p, luaBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(luaBin, "-e", fmt.Sprintf("dofile(%q); assert(thott_bot_prices.p[505][1] == 50500)", p)).CombinedOutput()
		if err != nil {
			t.Fatalf("generated PricesData.lua failed to execute in lua: %v\n%s", err, out)
		}
	}
}
