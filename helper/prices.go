package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	priceRefreshInterval = 15 * time.Minute
	priceBackoffBase     = 30 * time.Second
	priceBackoffCap      = 30 * time.Minute
)

var validMarketRE = regexp.MustCompile(`^(us|eu|kr|tw)/(normal|pvp|hardcore|roleplay|roleplay-pvp)/(alliance|horde|neutral)$`)

type pricePack struct {
	V      int               `json:"v"`
	Market string            `json:"market"`
	AsOf   string            `json:"asOf"`
	Items  map[string][4]int `json:"items"`
}

type priceSyncer struct {
	account  *accountStore
	baseURL  string
	client   *http.Client
	onMarket func(string)

	mu            sync.Mutex
	wowDir        string
	market        string
	authoritative bool
	etag          string
	asOf          string
	lastErr       string
	retryAfter    time.Duration
	epoch         uint64
	wake          chan struct{}
}

func newPriceSyncer(account *accountStore, initialMarket string, onMarket func(string)) *priceSyncer {
	if !validMarketRE.MatchString(initialMarket) {
		initialMarket = ""
	}
	return &priceSyncer{
		account:  account,
		baseURL:  thottMCPURL,
		client:   &http.Client{Timeout: 20 * time.Second},
		onMarket: onMarket,
		market:   initialMarket,
		wake:     make(chan struct{}, 1),
	}
}

func (p *priceSyncer) setWowDir(dir string) {
	p.mu.Lock()
	changed := p.wowDir != dir
	p.wowDir = dir
	p.mu.Unlock()
	if changed {
		p.trigger()
	}
}

func (p *priceSyncer) setMarket(market string, authoritative bool) {
	market = strings.TrimSpace(strings.ToLower(market))
	if !validMarketRE.MatchString(market) {
		return
	}
	p.mu.Lock()
	if p.authoritative && !authoritative {
		p.mu.Unlock()
		return
	}
	changed := p.market != market
	if authoritative {
		p.authoritative = true
	}
	if changed {
		p.market = market
		p.etag = ""
	}
	p.mu.Unlock()
	if changed {
		if p.onMarket != nil {
			p.onMarket(market)
		}
		p.trigger()
	}
}

func (p *priceSyncer) resetETag() {
	p.mu.Lock()
	p.etag = ""
	p.mu.Unlock()
	p.trigger()
}

func (p *priceSyncer) reset() {
	p.mu.Lock()
	p.authoritative = false
	p.etag = ""
	p.asOf = ""
	p.lastErr = ""
	p.epoch++
	p.mu.Unlock()
}

func (p *priceSyncer) status() (market, asOf, lastErr string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.market, p.asOf, p.lastErr
}

func (p *priceSyncer) trigger() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *priceSyncer) run(ctx context.Context) {
	failAttempt := 0
	nextDelay := func(transientErr bool, retryAfter time.Duration) time.Duration {
		if !transientErr {
			failAttempt = 0
			return jitteredInterval(priceRefreshInterval, 0.15)
		}
		d := fullJitterBackoff(failAttempt, priceBackoffBase, priceBackoffCap, retryAfter)
		failAttempt++
		return d
	}
	timer := time.NewTimer(nextDelay(p.refreshWithRetry(ctx)))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			timer.Reset(nextDelay(p.refreshWithRetry(ctx)))
		case <-p.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			failAttempt = 0
			timer.Reset(nextDelay(p.refreshWithRetry(ctx)))
		}
	}
}

func (p *priceSyncer) refreshWithRetry(ctx context.Context) (transientErr bool, retryAfter time.Duration) {
	p.refresh(ctx)
	p.mu.Lock()
	err, ra := p.lastErr, p.retryAfter
	p.retryAfter = 0
	p.mu.Unlock()
	return err != "", ra
}

func (p *priceSyncer) refresh(ctx context.Context) bool {
	if p.account == nil || !p.account.signedIn() {
		return false
	}
	p.mu.Lock()
	dir, market, etag, epoch := p.wowDir, p.market, p.etag, p.epoch
	p.mu.Unlock()
	if dir == "" || market == "" {
		return false
	}
	addonDir := filepath.Join(addOnsDir(dir), "thott-bot-chat")
	if info, err := os.Stat(addonDir); err != nil || !info.IsDir() {
		return false
	}
	url := strings.TrimRight(p.baseURL, "/") + "/prices/v1/" + market + ".json"
	resp, err := p.account.doAuthed(ctx, p.client, func(tok string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		return req, nil
	})
	if err != nil {
		if !p.account.signedIn() {
			return false
		}
		p.setErr("couldn't reach thott.bot for auction prices")
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return false
	}
	if resp.StatusCode == http.StatusNotModified {
		p.setErr("")
		return false
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<10))
		if ra := parseRetryAfter(resp.Header.Get("Retry-After")); ra > 0 {
			p.mu.Lock()
			p.retryAfter = ra
			p.mu.Unlock()
		}
		p.setErr(fmt.Sprintf("auction prices unavailable (%d)", resp.StatusCode))
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		p.setErr("couldn't read auction prices")
		return false
	}
	var pack pricePack
	if err := json.Unmarshal(raw, &pack); err != nil || pack.V != 1 || len(pack.Items) == 0 {
		p.setErr("auction prices response was invalid")
		return false
	}
	p.mu.Lock()
	stale := p.epoch != epoch || p.market != market
	p.mu.Unlock()
	if stale {
		return false
	}
	lua := formatPricesLua(pack)
	dest := filepath.Join(addonDir, "PricesData.lua")
	if err := writeFileAtomic(dest, lua); err != nil {
		logf("Couldn't write auction prices: %v", err)
		if runtime.GOOS == "darwin" && errors.Is(err, os.ErrPermission) {
			p.setErr("macOS blocked updating auction prices. Allow thott.bot in System Settings → Privacy & Security → App Management.")
		} else {
			p.setErr("couldn't write auction prices")
		}
		return false
	}
	nextETag := resp.Header.Get("ETag")
	p.mu.Lock()
	if p.epoch == epoch && p.market == market {
		p.etag = nextETag
		p.asOf = pack.AsOf
		p.lastErr = ""
	}
	p.mu.Unlock()
	logf("Updated auction prices for %s (%d items)", market, len(pack.Items))
	return true
}

func (p *priceSyncer) setErr(msg string) {
	p.mu.Lock()
	p.lastErr = msg
	p.mu.Unlock()
}

func inferMarketFromSnapshot(snap syncSnapshot) string {
	region := strings.ToLower(strings.TrimSpace(snap.Region))
	faction := strings.ToLower(strings.TrimSpace(snap.Faction))
	if region != "us" && region != "eu" && region != "kr" && region != "tw" {
		return ""
	}
	if faction != "alliance" && faction != "horde" {
		return ""
	}
	ruleset := "normal"
	if snap.Hardcore {
		ruleset = "hardcore"
	} else {
		r := strings.ToLower(strings.TrimSpace(snap.Realm))
		switch {
		case r == "pvp":
			ruleset = "pvp"
		case r == "roleplay-pvp" || r == "rp-pvp" || r == "rppvp":
			ruleset = "roleplay-pvp"
		case r == "roleplay" || r == "rp":
			ruleset = "roleplay"
		case r == "hardcore" || r == "hc":
			ruleset = "hardcore"
		}
	}
	return region + "/" + ruleset + "/" + faction
}

// formatPricesLua renders a pricePack as chunked Lua 5.1 assignments so large
// markets never approach Lua's per-function constant pool limit.
func formatPricesLua(pack pricePack) []byte {
	type entry struct {
		id  int
		row [4]int
	}
	rows := make([]entry, 0, len(pack.Items))
	for k, v := range pack.Items {
		id, err := strconv.Atoi(k)
		if err != nil || id <= 0 || v[0] <= 0 {
			continue
		}
		rows = append(rows, entry{id: id, row: v})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].id < rows[j].id })

	var b bytes.Buffer
	b.WriteString("-- Auto-updated hourly by thott.bot.\n")
	b.WriteString("local p = {}\n")
	const chunk = 500
	for i := 0; i < len(rows); i += chunk {
		end := i + chunk
		if end > len(rows) {
			end = len(rows)
		}
		b.WriteString("(function()\n")
		for _, e := range rows[i:end] {
			fmt.Fprintf(&b, "p[%d]={%d,%d,%d,%d}\n", e.id, e.row[0], e.row[1], e.row[2], e.row[3])
		}
		b.WriteString("end)();\n")
	}
	fmt.Fprintf(&b, "thott_bot_prices={m=%q,t=%q,p=p}\n", pack.Market, pack.AsOf)
	return b.Bytes()
}
