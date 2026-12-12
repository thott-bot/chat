local _, T = ...

local Format = {}
T.Format = Format

function Format.Escape(text)
    return (tostring(text or ""):gsub("|", "||"))
end

local AGENT_NAMES = {
    codex = "Codex",
    claude = "Claude",
    hermes = "Hermes",
    gemini = "Gemini",
    opencode = "OpenCode",
    copilot = "Copilot",
    goose = "Goose",
    kiro = "Kiro",
    cline = "Cline",
    droid = "Droid",
}

function Format.Agent(thread)
    local id = thread and thread.agent or "codex"
    return AGENT_NAMES[id] or (id:gsub("^%l", string.upper))
end

function Format.Ago(seconds)
    seconds = math.max(0, math.floor(seconds))
    if seconds < 60 then
        return "Just now"
    elseif seconds < 3600 then
        return math.floor(seconds / 60) .. "m ago"
    elseif seconds < 86400 then
        return math.floor(seconds / 3600) .. "h ago"
    end
    return math.floor(seconds / 86400) .. "d ago"
end

local function verbAgo(verb, at)
    local diff = math.max(0, time() - at)
    if diff < 60 then
        return verb .. " just now"
    elseif diff < 3600 then
        return verb .. " " .. math.floor(diff / 60) .. "m ago"
    elseif diff < 86400 then
        return verb .. " " .. math.floor(diff / 3600) .. "h ago"
    end
    return verb .. " " .. math.floor(diff / 86400) .. "d ago"
end

function Format.SyncStatus(syncedAt, savedAt)
    if syncedAt and syncedAt > 0 then
        return verbAgo("Synced", syncedAt)
    end
    if savedAt and savedAt > 0 then
        return verbAgo("Saved", savedAt)
    end
    return "Not synced yet"
end

function Format.SyncAgo(at)
    return Format.SyncStatus(at, nil)
end

function Format.Clock(seconds)
    seconds = math.max(0, math.floor(seconds))
    return string.format("%d:%02d", math.floor(seconds / 60), seconds % 60)
end

function Format.Status(thread, now)
    local state = thread.state
    if state == "needs_you" then
        if not thread.approval then
            return "Waiting for your answer"
        end
        if thread.approval.kind == "plan" then
            return "Plan ready for approval"
        elseif thread.approval.kind == "question" then
            return "Waiting for your answer"
        end
        return thread.approval.kind == "file" and "Wants to change files" or "Wants to run a command"
    elseif state == "error" then
        return "Stopped"
    elseif state == "active" then
        local activity = thread.activity and thread.activity ~= "" and thread.activity or "Working"
        return activity .. " · " .. Format.Clock(now - (thread.since or thread.updated))
    elseif state == "queued" then
        return "Starting…"
    end
    return Format.Ago(now - thread.updated)
end

local waiting, failed = {}, {}
local blockCache, blockCount = {}, 0
local BLOCK_CACHE_MAX = 64

local LOOKUP = {
    item = function(id)
        local name, link = C_Item.GetItemInfo(id)
        if not name and not failed["item:" .. id] then
            waiting["item:" .. id] = true
            C_Item.RequestLoadItemDataByID(id)
        end
        return name, link
    end,
    spell = function(id)
        local name = C_Spell.GetSpellName(id)
        if not name and not failed["spell:" .. id] then
            waiting["spell:" .. id] = true
            C_Spell.RequestLoadSpellData(id)
        end
        return name, name and C_Spell.GetSpellLink(id)
    end,
}

function Format.Loaded(key, success)
    local was = waiting[key]
    waiting[key] = nil
    if success == false then
        failed[key] = true
    end
    if was and success ~= false then
        wipe(blockCache)
        blockCount = 0
        return true
    end
    return false
end

local function linkify(text)
    text = text:gsub("%[([^%]]+)%]%((%a+):(%d+)%)", function(label, kind, id)
        local lookup = LOOKUP[kind]
        local name, link
        if lookup then
            name, link = lookup(tonumber(id))
        end
        return link and name:lower() == label:lower() and link or label
    end)
    return (text:gsub("%[([^%]]+)%]%(https?://[^%s%)]+%)", "%1"))
end

local function emphasise(text, colour)
    text = Format.Escape(text):gsub("%*%*([^*]+)%*%*", "|c" .. colour .. "%1|r")
    return linkify((text:gsub("`([^`]+)`", "|c" .. colour .. "%1|r")))
end

function Format.Blocks(source, colour)
    local key = colour .. "\0" .. source
    local cached = blockCache[key]
    if cached then
        return cached
    end
    local blocks, fenced, codeLines = {}, false, nil
    local function flushCode()
        if codeLines and #codeLines > 0 then
            local raw = table.concat(codeLines, "\n")
            table.insert(blocks, { kind = "code", raw = raw, text = "|c" .. colour .. Format.Escape(raw) .. "|r" })
        end
        codeLines = nil
    end
    for line in (source .. "\n"):gmatch("(.-)\r?\n") do
        if line:find("^```") then
            if fenced then
                flushCode()
            else
                codeLines = {}
            end
            fenced = not fenced
        elseif fenced then
            table.insert(codeLines, line)
        elseif line:find("%S") then
            local item = line:match("^%s*[%-%*] (.*)$")
            table.insert(blocks, { kind = item and "item" or "paragraph", text = emphasise(item or line, colour) })
        end
    end
    flushCode()
    if blockCount >= BLOCK_CACHE_MAX then
        wipe(blockCache)
        blockCount = 0
    end
    blockCache[key] = blocks
    blockCount = blockCount + 1
    return blocks
end
