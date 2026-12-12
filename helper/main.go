package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"fyne.io/systray"
)

var version = "dev"

const fromWatchEnv = "THOTT_BOT_CHAT_FROM_WATCH"

func main() {
	dir := configDir()
	if dir == "" {
		fmt.Fprintln(os.Stderr, "thott.bot couldn't find your user settings folder. Set up a user profile before starting it.")
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "thott.bot couldn't open your settings folder: %v\n", err)
		return
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "thott.bot couldn't protect your settings folder: %v\n", err)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "--watch" {
		runWatcher()
		return
	}
	release, ok := lockFile(filepath.Join(configDir(), "tray.lock"), os.Getenv(handoffEnv) == "1")
	if !ok {
		return
	}
	defer release()
	openLog("")
	movedFrom := os.Getenv(movedFromEnv)
	os.Unsetenv(handoffEnv)
	os.Unsetenv(movedFromEnv)
	s := loadSettings()
	if exe, from, err := placeApp(&s); err != nil {
		logf("Couldn't move thott.bot to the folder for apps: %v", err)
	} else if exe != "" {
		err := launchApp(exe, movedFromEnv+"="+from)
		if err == nil {
			logf("Moved thott.bot to %s; opening it there", exe)
			return
		}
		logf("Couldn't open %s: %v", exe, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := &app{
		ctx: ctx, cancel: cancel, loopDone: make(chan struct{}),
		fromWatch: os.Getenv(fromWatchEnv) == "1", settings: s, leftovers: leftovers(movedFrom),
		rescan: make(chan struct{}, 1), checkNow: make(chan struct{}, 1), origins: map[string]string{},
	}
	a.account = newAccountStore(a.publish)
	a.syncer = newSyncer(a.account, func() {
		a.mu.Lock()
		sess := a.sess
		a.mu.Unlock()
		if sess != nil {
			sess.notifySynced()
		}
		a.publish()
	})
	a.prices = newPriceSyncer(a.account, s.Market, a.saveMarket)
	a.account.onSignOut = func() {
		a.syncer.reset()
		a.prices.reset()
	}
	a.syncer.onMarket = a.prices.setMarket
	a.ui = newLocalUI(a)
	go a.prices.run(ctx)
	if a.account.signedIn() {
		go a.syncer.checkStatus(ctx)
	}
	go a.refreshCLIStatus()
	a.exit = a.requestQuit
	os.Unsetenv(fromWatchEnv)
	logf("thott.bot %s started (%s)", version, map[bool]string{true: "opened with WoW", false: "opened by hand"}[a.fromWatch])
	// Shut down after the tray loop returns, not in an exit callback. On macOS the tray library does not call the
	// exit callback for Quit. On Windows it calls it while the process exits.
	systray.Run(a.trayReady, nil)
	a.shutdown()
}

type app struct {
	ctx       context.Context
	cancel    context.CancelFunc
	loopDone  chan struct{}
	exit      func()
	fromWatch bool
	rescan    chan struct{}
	checkNow  chan struct{}
	origins   map[string]string
	// removeErrs is used only by removeLeftovers, on the loop goroutine.
	removeErrs map[string]string

	mu          sync.Mutex
	settings    settings
	wowDir      string
	running     bool
	restart     bool
	sess        *session
	stopSess    func()
	stopSync    func()
	stopLogSync func()
	account     *accountStore
	syncer      *syncer
	prices      *priceSyncer
	ui          *localUI
	problem     string
	folderErr   string
	findAgent   func(string) string
	cliChecked  bool
	cliCheckAt  time.Time
	cliProblem  string
	updateVer   string
	updateURL   string
	updateStage updateStage
	staged      string
	stageDir    string
	leftovers   []string
	checking    updateCheck
	show        func(trayView)
	shown       trayView
}

type trayView struct {
	status, detail, update string
	alert                  bool
	choose, runWithWoW     bool
	install                bool
	signedIn               bool
	check                  updateCheck
	updating               updateStage
}

func (a *app) loop() {
	defer close(a.loopDone)
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	for {
		if a.ctx.Err() != nil {
			return
		}
		a.poll()
		a.removeLeftovers()
		a.installWhenIdle()
		select {
		case <-a.ctx.Done():
			return
		case <-tick.C:
		case <-a.rescan:
		}
	}
}

func (a *app) poll() {
	a.mu.Lock()
	dir, saved := a.wowDir, a.settings.WowDir
	a.mu.Unlock()
	if dir == "" {
		if dir = resolveWowDir(saved); dir == "" {
			a.publish()
			return
		}
		logf("WoW folder: %s", dir)
		a.mu.Lock()
		a.wowDir = dir
		a.folderErr = ""
		a.mu.Unlock()
		a.startSyncWatcher(dir)
		if !wowRunning(dir) {
			a.install(dir)
		}
		if a.prices != nil {
			a.prices.setWowDir(dir)
		}
	}
	running := wowRunning(dir)
	a.mu.Lock()
	was := a.running
	a.running = running
	a.mu.Unlock()
	switch {
	case running && !was:
		logf("World of Warcraft started")
		withChat := a.chatEnabled(dir)
		if installNeededFor(dir, withChat) {
			logf("The addon, its payload file, or its slot and bit addons are missing or outdated; restart WoW to finish setup")
			a.mu.Lock()
			a.restart = true
			a.mu.Unlock()
			a.writeAppPayload(dir, "restart", restartNote)
		} else if withChat {
			a.startSession(dir)
		} else {
			a.startLogSync(dir)
		}
	case !running && was:
		logf("World of Warcraft exited")
		a.stopSession()
		a.stopLogSyncWatcher()
		if a.syncer != nil {
			go a.syncer.scanSavedVariables(a.ctx, dir)
		}
		a.mu.Lock()
		a.restart = false
		a.mu.Unlock()
		a.install(dir)
		a.mu.Lock()
		quitWithWoW := autostartSupported && a.settings.RunWithWoW
		a.mu.Unlock()
		if quitWithWoW {
			logf("Quitting because Run with WoW is on")
			a.installUpdate(false)
			a.exit()
		}
	}
	if dir != "" && a.chatEnabled(dir) {
		a.refreshCLIStatusIfStale()
	}
	a.publish()
}

func (a *app) agentFinder() func(string) string {
	a.mu.Lock()
	fn := a.findAgent
	a.mu.Unlock()
	if fn != nil {
		return fn
	}
	return findInstalled
}

func (a *app) refreshCLIStatus() {
	find := a.agentFinder()
	problem := ""
	if find("codex") == "" && find("claude") == "" && !anyACPInstalled(find) {
		problem = "No supported CLI found. Install the Codex CLI, the Claude Code CLI or another supported CLI (such as Gemini CLI, Copilot CLI or OpenCode) to use in-game chat."
	}
	a.mu.Lock()
	changed := !a.cliChecked || a.cliProblem != problem
	a.cliChecked = true
	a.cliCheckAt = time.Now()
	a.cliProblem = problem
	a.mu.Unlock()
	if changed {
		a.publish()
	}
}

func (a *app) refreshCLIStatusIfStale() {
	a.mu.Lock()
	if a.sess != nil || (a.cliChecked && time.Since(a.cliCheckAt) < 30*time.Second) {
		a.mu.Unlock()
		return
	}
	a.cliCheckAt = time.Now()
	a.mu.Unlock()
	go a.refreshCLIStatus()
}

func (a *app) chatEnabled(dir string) bool {
	a.mu.Lock()
	choice := a.settings.InGameChat
	a.mu.Unlock()
	if choice != nil {
		return *choice
	}
	return chatModeNeededWith(dir, a.agentFinder())
}

func (a *app) setInGameChat(on bool) {
	a.mu.Lock()
	a.settings.InGameChat = &on
	s, dir, running := a.settings, a.wowDir, a.running
	a.mu.Unlock()
	if err := saveSettings(s); err != nil {
		logf("Couldn't save In-game chat setting: %v", err)
		return
	}
	if on {
		go a.refreshCLIStatus()
	}
	if dir != "" {
		if !running {
			a.install(dir)
		} else if on {
			if installNeededFor(dir, true) {
				a.mu.Lock()
				a.restart = true
				a.mu.Unlock()
				a.writeAppPayload(dir, "restart", restartNote)
			} else {
				a.stopLogSyncWatcher()
				a.startSession(dir)
			}
		} else {
			a.stopSession()
			if !installNeededFor(dir, false) {
				a.mu.Lock()
				a.restart = false
				a.mu.Unlock()
			}
			a.startLogSync(dir)
		}
	}
	a.publish()
}

func (a *app) uiStatus() uiStatus {
	v := a.view()
	a.mu.Lock()
	dir, running, restart, prob, folderErr := a.wowDir, a.running, a.restart, a.problem, a.folderErr
	sess, cliProblem := a.sess, a.cliProblem
	a.mu.Unlock()
	chars := []syncedCharacterSummary{}
	lastSyncedName, lastSyncedAt, syncErr, offline := "", int64(0), "", false
	acct := accountStatus{BattlenetAvailable: true}
	bn := battlenetUIState{Available: true, Phase: "unlinked"}
	if a.syncer != nil {
		chars = a.syncer.characters()
		lastSyncedName, lastSyncedAt, syncErr, offline = a.syncer.syncDetails()
		acct, bn = a.syncer.accountSummary()
	}
	authErr := ""
	if a.account != nil {
		authErr = a.account.authError()
	}
	pricesMarket, pricesAsOf, pricesErr := "", "", ""
	if a.prices != nil {
		pricesMarket, pricesAsOf, pricesErr = a.prices.status()
	}
	inGameChat := dir != "" && a.chatEnabled(dir)
	addonConnected := false
	chatStatus, chatProblem := "", ""
	chatThreads := 0
	if sess != nil {
		sv := sess.view()
		if !sv.hello.IsZero() {
			addonConnected = true
			chatThreads = sv.threads
			chatStatus = fmt.Sprintf("%d %s", sv.threads, map[bool]string{true: "chat", false: "chats"}[sv.threads == 1])
		}
		if sv.codex == "missing" && !sv.claude && !sv.acp {
			if sv.claudeInstalled {
				chatProblem = "The Claude Code CLI isn't signed in. Open your terminal and sign in to the Claude Code CLI to use in-game chat."
			} else {
				chatProblem = "No supported CLI found. Install the Codex CLI, the Claude Code CLI or another supported CLI (such as Gemini CLI, Copilot CLI or OpenCode) to use in-game chat."
			}
		} else if sv.codex == "signed-out" && !sv.claude && !sv.acp {
			chatProblem = "The Codex CLI isn't signed in. Open your terminal and sign in to the Codex CLI to use in-game chat."
		}
	} else if inGameChat {
		chatProblem = cliProblem
	}
	return uiStatus{
		WowDir:          dir,
		FolderError:     folderErr,
		SignedIn:        v.signedIn,
		AuthError:       authErr,
		Account:         acct.Account,
		Email:           acct.Email,
		Plan:            acct.Plan,
		AccountDeleting: acct.Deleting,
		BattlenetLinked: bn.Linked,
		Battlenet:       bn,
		Running:         running,
		AddonConnected:  addonConnected,
		Restart:         restart,
		Offline:         offline,
		SetupError:      prob,
		SyncError:       syncErr,
		Error:           firstOf(prob, syncErr),
		RunWithWoW:          v.runWithWoW,
		RunWithWoWAvailable: autostartSupported,
		InGameChat:      inGameChat,
		ChatStatus:      chatStatus,
		ChatThreads:     chatThreads,
		ChatProblem:     chatProblem,
		LastSyncedName:  lastSyncedName,
		LastSyncedAt:    lastSyncedAt,
		PricesMarket:    pricesMarket,
		PricesAsOf:      pricesAsOf,
		PricesError:     pricesErr,
		Characters:      chars,
	}
}

func (a *app) openUI() {
	if a.ui != nil {
		a.ui.open()
	}
}

func (a *app) saveMarket(market string) {
	a.mu.Lock()
	if a.settings.Market == market {
		a.mu.Unlock()
		return
	}
	a.settings.Market = market
	s := a.settings
	a.mu.Unlock()
	_ = saveSettings(s)
}

func (a *app) install(dir string) {
	done, err := installFor(dir, a.chatEnabled(dir))
	for _, d := range done {
		logf("Setup: %s", d)
	}
	if err == nil && a.prices != nil {
		a.prices.setWowDir(dir)
		// Only wipe the ETag and force an immediate price download when PricesData.lua is missing or still the empty stub.
		pricesPath := filepath.Join(addOnsDir(dir), "thott-bot-chat", "PricesData.lua")
		if info, statErr := os.Stat(pricesPath); statErr != nil || info.IsDir() || info.Size() <= 120 {
			a.prices.resetETag()
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.problem = ""
	if err != nil {
		logf("Setup failed: %v", err)
		if runtime.GOOS == "darwin" && errors.Is(err, os.ErrPermission) {
			a.problem = "macOS blocked updating WoW addons. Allow thott.bot in System Settings → Privacy & Security → App Management."
		} else {
			a.problem = "Setup failed: " + err.Error()
		}
	}
}

// writeAppPayload writes the payload while no session runs. Only an installed addon reads the payload, so the app
// does not create a missing file.
func (a *app) writeAppPayload(dir, codex, note string) {
	path := payloadPath(dir)
	if !isFile(path) {
		return
	}
	w := &payloadWriter{path: path}
	if _, err := w.write(payload{V: protocolVersion, Helper: version, Codex: codex, Note: note}, time.Now()); err != nil {
		logf("Couldn't write the %s payload: %v", codex, err)
		a.mu.Lock()
		a.problem = "Couldn't write the payload: " + oneLine(err.Error())
		a.mu.Unlock()
	}
}

func (a *app) startSession(dir string) {
	a.stopSession()
	ctx, cancel := context.WithCancel(a.ctx)
	s := newSession(dir, a.origins, a.publish)
	if a.syncer != nil {
		s.onSync = func(raw []byte) {
			go a.syncer.uploadRaw(ctx, raw)
		}
		s.syncedAt = func() int64 {
			_, at, _, _ := a.syncer.syncDetails()
			return at
		}
	}
	done := make(chan struct{})
	go func() {
		s.run(ctx)
		close(done)
	}()
	a.mu.Lock()
	a.sess, a.stopSess = s, func() { cancel(); <-done }
	a.mu.Unlock()
}

func (a *app) startSyncWatcher(dir string) {
	if a.syncer == nil {
		return
	}
	a.stopSyncWatcher()
	ctx, cancel := context.WithCancel(a.ctx)
	done := make(chan struct{})
	go func() {
		a.syncer.watchSavedVariables(ctx, dir)
		close(done)
	}()
	a.mu.Lock()
	a.stopSync = func() { cancel(); <-done }
	a.mu.Unlock()
}

func (a *app) stopSyncWatcher() {
	a.mu.Lock()
	stop := a.stopSync
	a.stopSync = nil
	a.mu.Unlock()
	if stop != nil {
		stop()
	}
}

func (a *app) startLogSync(dir string) {
	if a.syncer == nil {
		return
	}
	a.stopLogSyncWatcher()
	ctx, cancel := context.WithCancel(a.ctx)
	done := make(chan struct{})
	go func() {
		watchLog(ctx, logPath(dir), nil, func(raw []byte) {
			go a.syncer.uploadRaw(ctx, raw)
		})
		close(done)
	}()
	a.mu.Lock()
	a.stopLogSync = func() { cancel(); <-done }
	a.mu.Unlock()
}

func (a *app) stopLogSyncWatcher() {
	a.mu.Lock()
	stop := a.stopLogSync
	a.stopLogSync = nil
	a.mu.Unlock()
	if stop != nil {
		stop()
	}
}

func (a *app) signIn() {
	if a.ui != nil {
		a.ui.openSignIn()
	}
}

func (a *app) afterSignIn() {
	a.mu.Lock()
	dir := a.wowDir
	a.mu.Unlock()
	if a.syncer != nil {
		baseCtx := a.ctx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		// Fetch account & Battle.net status before redirecting back so already-linked players
		// never see a brief "Link Battle.net" button flash and disappear.
		statusCtx, cancel := context.WithTimeout(baseCtx, 2*time.Second)
		a.syncer.checkStatus(statusCtx)
		timedOut := statusCtx.Err() != nil
		cancel()
		if timedOut && baseCtx.Err() == nil {
			go a.syncer.checkStatus(baseCtx)
		}
		if dir != "" {
			go a.syncer.scanSavedVariables(baseCtx, dir)
		}
	}
	if a.prices != nil {
		a.prices.trigger()
	}
	a.publish()
}

func (a *app) signOut() {
	if a.account != nil {
		a.account.signOut()
	}
	a.publish()
}

func (a *app) stopSession() {
	a.mu.Lock()
	stop := a.stopSess
	a.sess, a.stopSess = nil, nil
	a.mu.Unlock()
	if stop != nil {
		stop()
	}
}

func (a *app) view() trayView {
	a.mu.Lock()
	defer a.mu.Unlock()
	v := trayView{update: a.updateVer, updating: a.updateStage, runWithWoW: autostartSupported && a.settings.RunWithWoW, detail: a.problem, check: a.checking}
	if a.account != nil {
		v.signedIn = a.account.signedIn()
	}
	syncCount, _, syncErr := 0, time.Time{}, ""
	if a.syncer != nil {
		syncCount, _, syncErr = a.syncer.status()
	}
	syncSummary := func() string {
		if syncErr != "" {
			return syncErr
		}
		if v.signedIn && syncCount > 0 {
			return fmt.Sprintf("Synced %d %s", syncCount, map[bool]string{true: "character", false: "characters"}[syncCount == 1])
		}
		return ""
	}
	switch {
	case a.wowDir == "":
		v.status, v.choose, v.alert = "WoW folder needed", true, true
	case a.restart:
		v.status, v.alert = "WoW restart needed", true
	case a.sess == nil && a.running:
		if v.signedIn {
			v.status = "Connected"
			v.detail = firstOf(a.problem, syncSummary())
		} else {
			v.status = "Signed out"
		}
	case a.sess == nil:
		v.status = "Waiting for WoW"
		v.detail = firstOf(a.problem, syncSummary())
	default:
		sv := a.sess.view()
		switch {
		case sv.codex == "missing" && !sv.claude && !sv.acp:
			if v.signedIn {
				v.status = "Connected"
			} else if sv.claudeInstalled {
				v.status, v.alert = "Claude Code CLI signed out", true
			} else {
				v.status, v.install, v.alert = "No supported CLI found", true, true
			}
		case sv.codex == "signed-out" && !sv.claude && !sv.acp:
			v.status, v.alert = "Codex CLI signed out", true
		case sv.hello.IsZero():
			v.status = "Waiting for the addon"
		default:
			v.status = "Connected"
		}
		v.detail = firstOf(a.problem, sv.problem)
		if v.detail == "" && !sv.hello.IsZero() {
			v.detail = fmt.Sprintf("%d %s", sv.threads, map[bool]string{true: "chat", false: "chats"}[sv.threads == 1])
			if s := syncSummary(); s != "" {
				v.detail += " · " + s
			}
		} else if v.detail == "" {
			v.detail = syncSummary()
		}
	}
	return v
}

func (a *app) publish() {
	v := a.view()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.show != nil && v != a.shown {
		a.shown = v
		a.show(v)
	}
}

func (a *app) setRunWithWoW(on bool) {
	if !autostartSupported {
		return
	}
	a.mu.Lock()
	a.settings.RunWithWoW = on
	s := a.settings
	a.mu.Unlock()
	if err := saveSettings(s); err != nil {
		logf("Couldn't save settings: %v", err)
		a.mu.Lock()
		a.settings.RunWithWoW = !on
		a.problem = "Couldn't save Run with WoW: " + oneLine(err.Error())
		a.mu.Unlock()
		a.publish()
		return
	}
	if on {
		a.startWatcher()
	} else if err := setAutostart(false, ""); err != nil {
		logf("Couldn't remove the login item: %v", err)
		a.mu.Lock()
		a.problem = "Couldn't remove the login item: " + oneLine(err.Error())
		a.mu.Unlock()
	} else {
		logf("Run with WoW is off")
	}
	a.publish()
}

func (a *app) startWatcher() {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err == nil {
		err = setAutostart(true, exe)
	}
	if err != nil {
		logf("Couldn't turn on Run with WoW: %v", err)
		a.mu.Lock()
		a.settings.RunWithWoW = false
		a.problem = "Couldn't turn on Run with WoW: " + oneLine(err.Error())
		s := a.settings
		a.mu.Unlock()
		if err := saveSettings(s); err != nil {
			logf("Couldn't save settings: %v", err)
		}
		return
	}
	cmd := exec.Command(exe, "--watch")
	if err := startDetached(cmd); err != nil {
		logf("Couldn't start the watcher: %v", err)
		a.mu.Lock()
		a.problem = "Couldn't start Run with WoW: " + oneLine(err.Error())
		a.mu.Unlock()
		return
	}
	go cmd.Wait()
	logf("Run with WoW is on: %s --watch starts at login", exe)
}

func (a *app) chooseFolder() {
	path, err := chooseFolder()
	if err != nil {
		logf("No folder chosen: %v", err)
		return
	}
	dir := normalizeChoice(path)
	if dir == "" {
		logf("%s isn't a World of Warcraft Forever folder", path)
		a.mu.Lock()
		a.folderErr = "WoW Forever isn't in that folder. Choose your World of Warcraft or _forever_ folder."
		a.mu.Unlock()
		a.publish()
		return
	}
	logf("Player chose %s", dir)
	a.stopSession()
	a.stopSyncWatcher()
	a.stopLogSyncWatcher()
	a.leaveRestart()
	a.mu.Lock()
	a.settings.WowDir, a.wowDir, a.running, a.restart, a.problem, a.folderErr = dir, "", false, false, "", ""
	s := a.settings
	a.mu.Unlock()
	if err := saveSettings(s); err != nil {
		logf("Couldn't save settings: %v", err)
	}
	select {
	case a.rescan <- struct{}{}:
	default:
	}
}

// Do not touch the tray after this. On macOS a menu call then blocks, because the main thread stopped.
func (a *app) requestQuit() {
	a.mu.Lock()
	a.show = nil
	a.mu.Unlock()
	systray.Quit()
}

func (a *app) shutdown() {
	logf("Quitting")
	a.cancel()
	<-a.loopDone
	a.stopSession()
	a.stopSyncWatcher()
	a.stopLogSyncWatcher()
	a.leaveRestart()
}

// leaveRestart replaces the restart notice when the app stops watching a running WoW. A WoW restart without the app
// does not update the addon.
func (a *app) leaveRestart() {
	a.mu.Lock()
	restart, dir := a.restart, a.wowDir
	a.mu.Unlock()
	if restart {
		a.writeAppPayload(dir, "offline", offlineNote)
	}
}
