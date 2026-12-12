local _, T = ...

local Sync = { at = 0 }
T.Sync = Sync

local CADENCE = { 2, 3, 5, 8, 13 }
local STALE = 30
local LOW = 16
-- The app makes a signal file play when a new payload is on disk. While the player waits for something, the addon
-- looks every LOOK seconds, so a change shows at most that much later, and no slot is loaded while nothing changed.
-- With nothing awaited it looks every IDLE looks. Every VERIFY looks it checks that sound files still play.
local LOOK, IDLE, VERIFY = 0.5, 4, 10
local SIGNALS = "Interface\\AddOns\\thott-bot-chat-payload\\signal\\"

local timer, step
-- Why the sound files don't play, or nil once one did.
local silent = "not checked"
-- Why the signal files are not used again in this UI session, after they were wrong once.
local broken
-- looks and lookTime measure PlaySoundFile itself.
local looked, looks, lookTime = 0, 0, 0

-- Why slots are loaded by the clock. Nil while the signal files say when to load.
local function unsignalled()
    local signal = T.Store.signal or {}
    return broken or silent or ((signal.ready or 0) == 0 or (signal.progress or 0) == 0) and "no signal files left" or nil
end

local due

local function schedule(delay)
    if timer then
        timer:Cancel()
    end
    timer = delay and C_Timer.NewTimer(delay, due) or nil
end

function due()
    timer = nil
    -- With signals, only a packet still in flight at the end of its ack window needs a load, and again while the
    -- load leaves it in flight.
    if not unsignalled() and not T.Store.Unsettled() then
        step = nil
        return
    end
    Sync.Now()
    if not unsignalled() and T.Store.Unsettled() and not timer then
        schedule(CADENCE[1])
    end
end

local function plays(name)
    local started = debugprofilestop and debugprofilestop() or 0
    local ok, will, handle = pcall(PlaySoundFile, SIGNALS .. name .. ".wav", "Master")
    if ok and will and handle then
        StopSound(handle)
    end
    looks, lookTime = looks + 1, lookTime + (debugprofilestop and debugprofilestop() or 0) - started
    return ok and will and true or false
end

local function raised(kind)
    local index = (T.Store.signal or {})[kind] or 0
    return index > 0 and plays(string.format("%s-%04d", kind, index)) and index
end

-- The ready file announces a change the player waits for. The progress file announces a running task's latest step,
-- which matters only while the window is open.
local function look()
    looked = looked + 1
    local waiting = T.Store.Awaiting()
    if T.Transport.SlotsLeft() == 0 or not waiting and looked % IDLE ~= 0 then
        return
    end
    local was = unsignalled()
    if not broken and (silent == "not checked" or looked % VERIFY == 0 and (waiting or T.Window.IsShown())) then
        silent = not plays("valid") and "sound is off" or nil
    end
    if not unsignalled() then
        local kind = raised("ready") and "ready" or T.Window.IsShown() and raised("progress") and "progress"
        local index = kind and T.Store.signal[kind]
        -- The app writes the payload that names the next file before it raises this one.
        if kind and Sync.Now() and (T.Store.signal or {})[kind] == index then
            broken = "a signal announced no new payload"
        end
    end
    if unsignalled() and not was then
        if waiting and not timer then
            step = 1
            schedule(CADENCE[1])
        end
        if T.Window.IsShown() then
            Sync.Fresh()
        end
    end
end

function Sync.Now()
    local loaded, reason = T.Transport.Load()
    if not loaded then
        schedule(nil)
        T.Fire("Problem", reason)
        return false
    end
    Sync.at = time()
    local left = T.Transport.SlotsLeft()
    if left <= LOW then
        T.Fire("Problem", left == 0 and "exhausted" or "low")
    end
    if not unsignalled() then
        step = nil
    elseif left > 0 and T.Store.Awaiting() then
        step = math.min((step or 0) + 1, #CADENCE)
        schedule(CADENCE[step])
    else
        step = nil
        schedule(nil)
    end
    return true
end

function Sync.Fresh()
    if unsignalled() and time() - Sync.at >= STALE then
        Sync.Now()
    end
end

-- What this UI session measured, for the app's log: times in microseconds.
function Sync.Measured(slots, save, log)
    local function micros(milliseconds)
        return math.floor(milliseconds * 1000 + 0.5)
    end
    return { signals = unsignalled() or "on", slots = slots, poll = micros(looks > 0 and lookTime / looks or 0), save = micros(save), log = micros(log) }
end

function Sync.ChatAvailable()
    return C_AddOns.DoesAddOnExist("thott-bot-chat-slot-001") and true or false
end

function Sync.Start()
    if not Sync.ChatAvailable() then
        return
    end
    T.Transport.Send({ type = "hello", addon = T.version })
    Sync.Now()
    if not PlaySoundFile then
        broken = "the client plays no sound files"
    elseif plays("empty") then
        broken = "an empty sound file plays"
    else
        C_Timer.NewTicker(LOOK, look)
    end
end

T.On("PacketSent", function(seq)
    if T.Store.Tracked(seq) and T.Store.Awaiting() then
        step = 1
        schedule(CADENCE[1])
    end
end)
