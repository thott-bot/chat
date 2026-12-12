package main

import (
	"io/fs"
	"strings"
	"sync"

	chat "github.com/thott-bot/addon"
	"golang.org/x/image/font/sfnt"
)

// The addon draws all text in its own PT Sans Narrow, and WoW has no fallback font, so a character the font does not
// have shows as an empty box. The app leaves those characters, mostly emoji, out of the text the game shows.
var drawable = sync.OnceValue(func() func(rune) bool {
	var fonts []*sfnt.Font
	for _, name := range []string{"Regular", "Bold"} {
		data, err := fs.ReadFile(chat.Addon, "thott-bot-chat/Media/PTSansNarrow-"+name+".ttf")
		if err == nil {
			var f *sfnt.Font
			if f, err = sfnt.Parse(data); err == nil {
				fonts = append(fonts, f)
				continue
			}
		}
		logf("Couldn't read the addon's %s font, so the app shows text unchanged: %v", name, err)
		return func(rune) bool { return true }
	}
	var mu sync.Mutex
	var buf sfnt.Buffer
	return func(r rune) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, f := range fonts {
			if i, err := f.GlyphIndex(&buf, r); err != nil || i == 0 {
				return false
			}
		}
		return true
	}
})

func shown(s string) string {
	clean := true
	for _, r := range s {
		if r >= 0x80 && !drawable()(r) {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	dropped := false
	for _, r := range s {
		switch {
		case r >= 0x80 && !drawable()(r):
			dropped = true
		case dropped && r == ' ' && (b.Len() == 0 || strings.HasSuffix(b.String(), " ") || strings.HasSuffix(b.String(), "\n")):
		default:
			b.WriteRune(r)
			dropped = false
		}
	}
	return b.String()
}
