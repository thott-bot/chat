local _, T = ...

local Context = {}
T.Context = Context

local REACTION = { "hostile", "hostile", "unfriendly", "neutral", "friendly", "friendly", "friendly", "friendly" }

local function plain(value)
    if issecretvalue(value) then
        return nil
    end
    return value
end

local function unitFullName(unit)
    local name, surname = UnitName(unit)
    name, surname = plain(name), plain(surname)
    if not name or name == "" then
        return nil
    end
    if type(surname) == "string" and surname ~= "" then
        return name .. " " .. surname
    end
    return name
end

local function target()
    if not UnitExists("target") then
        return nil
    end
    local kind, _, _, _, _, npc = strsplit("-", plain(UnitGUID("target")) or "")
    local who = (kind == "Creature" or kind == "Vehicle") and (" (npc:" .. npc .. ")") or (kind == "Player" and " (player)" or "")
    local name, level, class = unitFullName("target"), plain(UnitLevel("target")), plain(UnitClassification("target"))
    if not name and who == "" then
        return nil
    end
    return {
        string.format("Target:%s%s%s%s, %s", name and " " .. name or "", who, level and " level " .. level or "",
            (class and class ~= "normal") and (" " .. class) or "", REACTION[plain(UnitReaction("target", "player")) or 4] or "neutral"),
    }
end

local function auras(filter)
    local names = {}
    for index = 1, 40 do
        local aura = C_UnitAuras.GetAuraDataByIndex("player", index, filter)
        if not aura then
            break
        end
        local name = plain(aura.name)
        if name then
            table.insert(names, name)
        end
    end
    return names
end

local function buffs()
    local lines = {}
    local helpful = auras("HELPFUL")
    if #helpful > 0 then
        table.insert(lines, "Buffs: " .. table.concat(helpful, ", "))
    end
    local harmful = auras("HARMFUL")
    if #harmful > 0 then
        table.insert(lines, "Debuffs: " .. table.concat(harmful, ", "))
    end
    return #lines > 0 and lines or nil
end

local function linkToken(link)
    if type(link) ~= "string" then
        return nil
    end
    local kind, id, name = link:match("|H(%a+):(%d+)[^|]*|h%[([^%]]+)%]|h")
    if kind and id and name then
        return string.format("%s (%s:%s)", name, kind, id)
    end
    return nil
end

local function openWindow()
    local lines = {}
    if QuestFrame and QuestFrame:IsShown() then
        local title = GetTitleText and GetTitleText() or ""
        local qid = GetQuestID and GetQuestID() or 0
        local choices = {}
        for i = 1, (GetNumQuestChoices and GetNumQuestChoices() or 0) do
            local token = linkToken(GetQuestItemLink and GetQuestItemLink("choice", i))
            if token then
                table.insert(choices, token)
            end
        end
        local line = "Open quest: " .. (title ~= "" and title or "Quest") .. (qid > 0 and (" (quest:" .. qid .. ")") or "")
        if #choices > 0 then
            line = line .. " · reward choices: " .. table.concat(choices, ", ")
        end
        table.insert(lines, line)
    end
    if LootFrame and LootFrame:IsShown() and GetNumLootItems then
        local items = {}
        for i = 1, GetNumLootItems() do
            local token = linkToken(GetLootSlotLink and GetLootSlotLink(i))
            if token then
                table.insert(items, token)
            end
        end
        if #items > 0 then
            table.insert(lines, "Loot window: " .. table.concat(items, ", "))
        end
    end
    if MerchantFrame and MerchantFrame:IsShown() and GetMerchantNumItems then
        local items = {}
        local count = math.min(GetMerchantNumItems(), 20)
        for i = 1, count do
            local token = linkToken(GetMerchantItemLink and GetMerchantItemLink(i))
            if token then
                table.insert(items, token)
            end
        end
        if #items > 0 then
            table.insert(lines, "Vendor: " .. table.concat(items, ", "))
        end
    end
    if ClassTrainerFrame and ClassTrainerFrame:IsShown() and GetNumTrainerServices then
        local services = {}
        for i = 1, math.min(GetNumTrainerServices(), 20) do
            local name, sub, status = GetTrainerServiceInfo(i)
            if name and status == "available" then
                table.insert(services, sub and sub ~= "" and (name .. " (" .. sub .. ")") or name)
            end
        end
        if #services > 0 then
            table.insert(lines, "Trainer available: " .. table.concat(services, ", "))
        end
    end
    return #lines > 0 and lines or nil
end

local function luaErrors()
    local list = {}
    local raw = (BugGrabber and BugGrabber.GetSessionErrors and BugGrabber:GetSessionErrors())
        or (ScriptErrorsFrame and ScriptErrorsFrame.messages)
    if type(raw) ~= "table" or #raw == 0 then
        return nil
    end
    local start = math.max(1, #raw - 2)
    for i = start, #raw do
        local entry = raw[i]
        local msg = type(entry) == "table" and (entry.message or entry[1]) or tostring(entry)
        if msg and msg ~= "" then
            table.insert(list, "  " .. msg:gsub("%s+", " "):sub(1, 300))
        end
    end
    if #list == 0 then
        return nil
    end
    table.insert(list, 1, string.format("Recent Lua errors (%d):", #list))
    return list
end

Context.parts = {
    { key = "target", label = "Target", desc = "Current target's name, level and type", lines = target },
    { key = "window", label = "Game Windows", desc = "Open quest, loot, vendor or trainer", lines = openWindow },
    { key = "buffs", label = "Buffs and Debuffs", desc = "Active effects on your character", lines = buffs },
    { key = "errors", label = "Lua Errors", desc = "Recent UI and addon errors", lines = luaErrors },
}

local function playerLine()
    local name = unitFullName("player")
    if not name or name == "" then
        return nil
    end
    local level = plain(UnitLevel and UnitLevel("player"))
    local race = plain(UnitRace and UnitRace("player"))
    local class = plain(UnitClass and UnitClass("player"))
    local details = {}
    if level and level > 0 then
        table.insert(details, "Level " .. level)
    end
    if race and race ~= "" then
        table.insert(details, race)
    end
    if class and class ~= "" then
        table.insert(details, class)
    end
    return #details > 0 and string.format("Character: %s (%s)", name, table.concat(details, " ")) or ("Character: " .. name)
end

function Context.Text()
    if not T.settings.extras then
        return nil
    end
    local version, build = GetBuildInfo()
    local lines = { string.format("Game: WoW Forever %s.%s%s", version, build,
        C_GameRules.IsHardcoreActive() and " · hardcore" or "") }
    local who = playerLine()
    if who then
        table.insert(lines, who)
    end
    local header = #lines
    local anyEnabled = false
    for _, part in ipairs(Context.parts) do
        if T.settings.context[part.key] then
            anyEnabled = true
            local ok, partLines = pcall(part.lines)
            for _, line in ipairs(ok and partLines or {}) do
                table.insert(lines, line)
            end
        end
    end
    return ((anyEnabled and who ~= nil) or #lines > header) and table.concat(lines, "\n") or nil
end

function Context.Summary()
    if not T.settings.extras then
        return "Game Details Off"
    end
    local enabled = T.settings.context
    local labels = {}
    for _, part in ipairs(Context.parts) do
        if enabled[part.key] then
            table.insert(labels, part.label)
        end
    end
    if #labels == 0 then
        return "Game Details"
    end
    if #labels <= 2 then
        return table.concat(labels, " · ")
    end
    return #labels .. " Game Details"
end
