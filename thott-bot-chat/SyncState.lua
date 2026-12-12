local _, T = ...

local SyncState = {}
T.SyncState = SyncState

local REGIONS = { "us", "kr", "eu", "tw", "cn" }
local PUSH_DEBOUNCE = 20

local bankOpen = false
local mailOpen = false
local dirty = false
local pushWanted = false
local trailing = false
local containerPending = false
local lastPushAt = 0
local lastPushedUnix = nil
local lastPushedHash = nil

local function plain(value)
    if issecretvalue and issecretvalue(value) then
        return nil
    end
    return value
end

local function regionCode()
    if GetCurrentRegionName then
        local name = GetCurrentRegionName()
        if type(name) == "string" and name ~= "" then
            return name:lower()
        end
    end
    local id = GetCurrentRegion and GetCurrentRegion() or 1
    return REGIONS[id] or "us"
end

local function parseLink(link)
    if type(link) ~= "string" then
        return nil
    end
    local payload = link:match("|Hitem:([^|]+)|h")
    if not payload then
        return nil
    end
    local parts = { strsplit(":", payload) }
    local id = tonumber(parts[1])
    if not id or id == 0 then
        return nil
    end
    local enchant = tonumber(parts[2])
    local suffix = tonumber(parts[7])
    local numBonus = tonumber(parts[13]) or 0
    local bonus
    if numBonus > 0 then
        bonus = {}
        for i = 1, numBonus do
            local b = tonumber(parts[13 + i])
            if b then
                bonus[#bonus + 1] = b
            end
        end
        if #bonus == 0 then
            bonus = nil
        end
    end
    return {
        id = id,
        enchant = enchant and enchant ~= 0 and enchant or nil,
        suffix = suffix and suffix ~= 0 and suffix or nil,
        bonus = bonus,
    }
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

local function realmName()
    local realm = GetRealmName and GetRealmName() or ""
    return realm ~= "" and realm or "Forever"
end

local function characterKey()
    local name = unitFullName("player")
    if not name or name == "" then
        return nil
    end
    return regionCode() .. ":" .. realmName():lower() .. ":" .. name:lower()
end

local function captureEquipped()
    local items = {}
    for slot = 1, 19 do
        local link = GetInventoryItemLink and GetInventoryItemLink("player", slot)
        local parsed = parseLink(link)
        local id = parsed and parsed.id or (GetInventoryItemID and GetInventoryItemID("player", slot))
        if id and id > 0 then
            local entry = { slot = slot, id = id }
            if parsed then
                entry.enchant = parsed.enchant
                entry.suffix = parsed.suffix
                entry.bonus = parsed.bonus
            end
            if GetInventoryItemDurability then
                local cur, max = GetInventoryItemDurability(slot)
                if cur and max and max > 0 then
                    entry.dur = cur
                    entry.maxDur = max
                end
            end
            items[#items + 1] = entry
        end
    end
    return items
end

local function scanBag(bag, out)
    if not C_Container or not C_Container.GetContainerNumSlots then
        return
    end
    local slots = C_Container.GetContainerNumSlots(bag) or 0
    for slot = 1, slots do
        local info = C_Container.GetContainerItemInfo(bag, slot)
        if info and info.itemID then
            local parsed = parseLink(info.hyperlink)
            local entry = { id = info.itemID, count = info.stackCount or 1 }
            if parsed then
                entry.enchant = parsed.enchant
                entry.suffix = parsed.suffix
                entry.bonus = parsed.bonus
            end
            out[#out + 1] = entry
        end
    end
end

local function captureBags()
    local out = {}
    for bag = 0, (NUM_BAG_SLOTS or 4) do
        scanBag(bag, out)
    end
    return out
end

local function captureBank()
    local out = {}
    local bankBag = (Enum and Enum.BagIndex and Enum.BagIndex.Bank) or -1
    scanBag(bankBag, out)
    local bagSlots = NUM_BAG_SLOTS or 4
    local bankBags = NUM_BANKBAGSLOTS or 6
    for bag = bagSlots + 1, bagSlots + bankBags do
        scanBag(bag, out)
    end
    return out
end

local function captureQuests()
    local out = {}
    if not C_QuestLog or not C_QuestLog.GetNumQuestLogEntries then
        return out
    end
    for index = 1, C_QuestLog.GetNumQuestLogEntries() do
        local info = C_QuestLog.GetInfo(index)
        if info and not info.isHeader and not info.isHidden and info.questID then
            local objectives = {}
            for _, obj in ipairs(C_QuestLog.GetQuestObjectives(info.questID) or {}) do
                objectives[#objectives + 1] = {
                    have = obj.numFulfilled or 0,
                    need = obj.numRequired or 0,
                    text = (obj.text or ""):gsub("^%d+/%d+%s*", ""),
                }
            end
            out[#out + 1] = {
                id = info.questID,
                title = info.title or "",
                level = info.level or 0,
                complete = C_QuestLog.IsComplete(info.questID) and true or false,
                objectives = #objectives > 0 and objectives or nil,
            }
        end
    end
    return out
end

local function captureSkills()
    local out = {}
    if not C_SkillInfo or not C_SkillInfo.GetNumSkillLines then
        return out
    end
    for index = 1, C_SkillInfo.GetNumSkillLines() do
        local skill = C_SkillInfo.GetSkillLineInfo(index)
        if skill and not skill.isHeader and skill.name then
            out[#out + 1] = { name = skill.name, rank = skill.rank or 0, max = skill.maxRank or 0 }
        end
    end
    return out
end

local function captureLockouts()
    local out = {}
    if not GetNumSavedInstances or not GetSavedInstanceInfo then
        return out
    end
    local now = time()
    for index = 1, GetNumSavedInstances() do
        local name, _, reset, _, locked, extended, _, isRaid, _, difficultyName, numEncounters, encounterProgress = GetSavedInstanceInfo(index)
        if name and (locked or extended) and (reset or 0) > 0 then
            out[#out + 1] = {
                name = name,
                diff = difficultyName or "",
                raid = isRaid and true or false,
                resetAt = now + reset,
                progress = encounterProgress or 0,
                total = numEncounters or 0,
            }
        end
    end
    return out
end

local function captureCurrencies()
    if not C_CurrencyInfo or not C_CurrencyInfo.GetCurrencyListSize then
        return nil
    end
    local ok, out = pcall(function()
        local list = {}
        for index = 1, C_CurrencyInfo.GetCurrencyListSize() do
            local info = C_CurrencyInfo.GetCurrencyListInfo(index)
            if info and not info.isHeader and info.quantity and info.quantity > 0 and info.name then
                list[#list + 1] = { name = info.name, count = info.quantity }
            end
        end
        return #list > 0 and list or nil
    end)
    return ok and out or nil
end

local function captureTalents()
    if not C_SpecializationInfo or not C_Traits then
        return nil
    end
    local ok, out = pcall(function()
        local configID = C_SpecializationInfo.GetCombatConfigIDForSpecGroup(C_SpecializationInfo.GetActiveSpecGroup())
        local config = configID and C_Traits.GetConfigInfo(configID)
        local list = {}
        for _, treeID in ipairs(config and config.treeIDs or {}) do
            for _, nodeID in ipairs(C_Traits.GetTreeNodes(treeID)) do
                local node = C_Traits.GetNodeInfo(configID, nodeID)
                if node and node.activeRank and node.activeRank > 0 and node.activeEntry then
                    local entry = C_Traits.GetEntryInfo(configID, node.activeEntry.entryID)
                    local def = entry and entry.definitionID and C_Traits.GetDefinitionInfo(entry.definitionID)
                    if def and def.spellID then
                        list[#list + 1] = { spellId = def.spellID, rank = node.activeRank }
                    end
                end
            end
        end
        return #list > 0 and list or nil
    end)
    return ok and out or nil
end

local function captureMail()
    if not GetInboxNumItems or not GetInboxHeaderInfo then
        return nil
    end
    local ok, out = pcall(function()
        local count = GetInboxNumItems() or 0
        local gold = 0
        local items = {}
        for i = 1, count do
            local _, _, _, _, money, cod = GetInboxHeaderInfo(i)
            if money and money > 0 and (cod or 0) == 0 then
                gold = gold + money
            end
            for slot = 1, (ATTACHMENTS_MAX_RECEIVE or 16) do
                local link = GetInboxItemLink and GetInboxItemLink(i, slot)
                if link then
                    local parsed = parseLink(link)
                    local _, _, _, qty = GetInboxItem and GetInboxItem(i, slot)
                    if parsed then
                        items[#items + 1] = {
                            id = parsed.id,
                            count = qty or 1,
                            enchant = parsed.enchant,
                            suffix = parsed.suffix,
                            bonus = parsed.bonus,
                        }
                    end
                end
            end
        end
        return { money = gold, items = items }
    end)
    return ok and out or nil
end

local function captureAuctions()
    local ok, out = pcall(function()
        local list = {}
        if C_AuctionHouse and C_AuctionHouse.GetNumOwnedAuctions and C_AuctionHouse.GetOwnedAuctionInfo then
            for i = 1, C_AuctionHouse.GetNumOwnedAuctions() do
                local info = C_AuctionHouse.GetOwnedAuctionInfo(i)
                if info and info.status == 0 and info.itemKey and info.itemKey.itemID then
                    list[#list + 1] = {
                        id = info.itemKey.itemID,
                        count = info.quantity or 1,
                        buyout = info.buyoutAmount or 0,
                        bid = info.bidAmount or 0,
                        timeLeft = info.timeLeftSeconds or 0,
                    }
                end
            end
            return list
        end
        if GetNumAuctionItems and GetAuctionItemInfo then
            local _, total = GetNumAuctionItems("owner")
            for i = 1, (total or 0) do
                local _, _, count, _, _, _, _, minBid, _, buyout, bid, _, _, _, _, saleStatus, itemID = GetAuctionItemInfo("owner", i)
                if itemID and saleStatus == 0 then
                    list[#list + 1] = {
                        id = itemID,
                        count = count or 1,
                        buyout = buyout or 0,
                        bid = (bid and bid > 0) and bid or (minBid or 0),
                    }
                end
            end
            return list
        end
        return nil
    end)
    return ok and out or nil
end

local function captureOpenRecipes(store)
    store.recipes = store.recipes or {}
    if C_TradeSkillUI and C_TradeSkillUI.GetAllRecipeIDs and C_TradeSkillUI.GetBaseProfessionInfo then
        pcall(function()
            local prof = C_TradeSkillUI.GetBaseProfessionInfo()
            if not prof or not prof.professionName or prof.professionName == "" then
                return
            end
            local list = {}
            for _, recipeID in ipairs(C_TradeSkillUI.GetAllRecipeIDs() or {}) do
                local info = C_TradeSkillUI.GetRecipeInfo(recipeID)
                if info and info.learned and info.name then
                    list[#list + 1] = info.name
                end
            end
            if #list > 0 then
                store.recipes[prof.professionName] = list
            end
        end)
        return
    end
    if GetTradeSkillLine and GetNumTradeSkills and GetTradeSkillInfo then
        pcall(function()
            local prof = GetTradeSkillLine()
            if not prof or prof == "" or prof == "UNKNOWN" then
                return
            end
            local list = {}
            for index = 1, GetNumTradeSkills() do
                local name, kind = GetTradeSkillInfo(index)
                if name and kind ~= "header" and kind ~= "subheader" then
                    list[#list + 1] = name
                end
            end
            if #list > 0 then
                store.recipes[prof] = list
            end
        end)
    end
end

local function fingerprint(entry)
    local eq, bag, bank = #entry.equipped, #entry.bags, #(entry.bank or {})
    local mailItems = entry.mail and #(entry.mail.items or {}) or 0
    local mailMoney = entry.mail and (entry.mail.money or 0) or 0
    local auc = #(entry.auctions or {})
    local sum = (entry.money or 0) + (entry.level or 0) * 17 + eq * 31 + bag * 53 + bank * 71 + #entry.quests * 97 + mailItems * 113 + mailMoney + auc * 131
    for _, item in ipairs(entry.equipped) do
        sum = sum + item.id + (item.enchant or 0) * 3 + (item.suffix or 0) * 7
    end
    for _, item in ipairs(entry.bags) do
        sum = sum + item.id * (item.count or 1)
    end
    for _, item in ipairs(entry.bank or {}) do
        sum = sum + item.id * (item.count or 1) * 5
    end
    return string.format("%s|%d|%d|%d|%d|%s|%s", entry.key, entry.level or 0, entry.money or 0, sum, #(entry.lockouts or {}), entry.bind or "", entry.zone or "")
end

function SyncState.Capture(includeBank)
    local key = characterKey()
    if not key then
        return nil
    end
    thott_bot_chat_sync = thott_bot_chat_sync or {}
    local prev = thott_bot_chat_sync[key] or {}
    local _, classFile = UnitClass("player")
    local _, raceFile = UnitRace("player")
    local xp, xpMax = plain(UnitXP and UnitXP("player")), plain(UnitXPMax and UnitXPMax("player"))
    local eq = captureEquipped()
    local bags = captureBags()
    -- WoW tears down item/money/quest APIs during PLAYER_LOGOUT or early load; keep the last good snapshot intact.
    if #eq == 0 and #bags == 0 and ((prev.equipped and #prev.equipped > 0) or (prev.bags and #prev.bags > 0)) then
        return prev
    end
    local entry = {
        v = 1,
        key = key,
        at = time(),
        region = regionCode(),
        realm = realmName(),
        name = unitFullName("player") or "",
        level = UnitLevel("player") or 0,
        xp = xp,
        xpMax = xpMax,
        rested = GetXPExhaustion and GetXPExhaustion() or 0,
        zone = GetZoneText and GetZoneText() or "",
        subzone = GetSubZoneText and GetSubZoneText() or "",
        class = classFile or UnitClass("player") or "",
        race = raceFile or UnitRace("player") or "",
        faction = UnitFactionGroup("player") or "",
        hardcore = C_GameRules and C_GameRules.IsHardcoreActive and C_GameRules.IsHardcoreActive() and true or false,
        money = GetMoney and GetMoney() or 0,
        currencies = captureCurrencies(),
        bind = GetBindLocation and GetBindLocation() or "",
        equipped = eq,
        talents = captureTalents() or prev.talents,
        bags = bags,
        bank = (includeBank or bankOpen) and captureBank() or prev.bank,
        bankAt = (includeBank or bankOpen) and time() or prev.bankAt,
        mail = mailOpen and captureMail() or prev.mail,
        mailAt = mailOpen and time() or prev.mailAt,
        auctions = prev.auctions,
        auctionsAt = prev.auctionsAt,
        quests = captureQuests(),
        skills = captureSkills(),
        recipes = prev.recipes,
        lockouts = captureLockouts(),
    }
    thott_bot_chat_sync[key] = entry
    return entry
end

function SyncState.LastAt()
    if lastPushedUnix then
        return lastPushedUnix
    end
    local key = characterKey()
    local entry = key and thott_bot_chat_sync and thott_bot_chat_sync[key]
    return entry and entry.pushedAt or nil
end

function SyncState.PushNow(force)
    if InCombatLockdown and InCombatLockdown() then
        dirty = true
        pushWanted = true
        return false
    end
    local entry = SyncState.Capture(bankOpen)
    if not entry then
        return false
    end
    local now = GetTime and GetTime() or time()
    local hash = fingerprint(entry)
    if not force then
        if hash == lastPushedHash then
            return false
        end
        if lastPushAt > 0 and now - lastPushAt < PUSH_DEBOUNCE then
            if not trailing and C_Timer and C_Timer.After then
                trailing = true
                local delay = math.max(1, PUSH_DEBOUNCE - (now - lastPushAt))
                C_Timer.After(delay, function()
                    trailing = false
                    SyncState.PushNow(false)
                end)
            end
            return false
        end
    end
    if T.Transport and T.Transport.PushSync and T.Transport.PushSync(entry) then
        lastPushAt = now
        lastPushedUnix = time()
        entry.pushedAt = lastPushedUnix
        lastPushedHash = hash
        return true
    end
    return false
end

local function scheduleContainerCapture()
    if containerPending then
        return
    end
    if C_Timer and C_Timer.After then
        containerPending = true
        C_Timer.After(1, function()
            containerPending = false
            if (bankOpen or mailOpen) and not (InCombatLockdown and InCombatLockdown()) then
                SyncState.Capture(bankOpen)
            end
        end)
    elseif not (InCombatLockdown and InCombatLockdown()) then
        SyncState.Capture(bankOpen)
    end
end

local function onEvent(_, event)
    if event == "PLAYER_LOGOUT" then
        SyncState.Capture(bankOpen)
        return
    elseif event == "BANKFRAME_OPENED" then
        bankOpen = true
        if not (InCombatLockdown and InCombatLockdown()) then
            SyncState.Capture(true)
        end
        return
    elseif event == "PLAYERBANKSLOTS_CHANGED" then
        if bankOpen then
            scheduleContainerCapture()
        end
        return
    elseif event == "BANKFRAME_CLOSED" then
        local wasOpen = bankOpen
        bankOpen = false
        if wasOpen then
            SyncState.PushNow(false)
        end
        return
    elseif event == "MAIL_SHOW" then
        mailOpen = true
        scheduleContainerCapture()
        return
    elseif event == "MAIL_INBOX_UPDATE" then
        if mailOpen then
            scheduleContainerCapture()
        end
        return
    elseif event == "MAIL_CLOSED" then
        local wasOpen = mailOpen
        mailOpen = false
        if wasOpen then
            SyncState.PushNow(false)
        end
        return
    elseif event == "OWNED_AUCTIONS_UPDATED" or event == "AUCTION_OWNED_LIST_UPDATE" then
        local key = characterKey()
        local list = captureAuctions()
        if key and list then
            thott_bot_chat_sync = thott_bot_chat_sync or {}
            thott_bot_chat_sync[key] = thott_bot_chat_sync[key] or {}
            thott_bot_chat_sync[key].auctions = list
            thott_bot_chat_sync[key].auctionsAt = time()
            SyncState.PushNow(false)
        end
        return
    elseif event == "TRADE_SKILL_SHOW" or event == "CRAFT_SHOW" then
        local key = characterKey()
        if key then
            thott_bot_chat_sync = thott_bot_chat_sync or {}
            thott_bot_chat_sync[key] = thott_bot_chat_sync[key] or {}
            captureOpenRecipes(thott_bot_chat_sync[key])
        end
        return
    elseif event == "PLAYER_REGEN_ENABLED" then
        if pushWanted then
            dirty, pushWanted = false, false
            SyncState.PushNow(false)
        elseif dirty then
            dirty = false
            SyncState.Capture(bankOpen)
        end
        return
    elseif event == "PLAYER_EQUIPMENT_CHANGED" or event == "PLAYER_ENTERING_WORLD" then
        if InCombatLockdown and InCombatLockdown() then
            dirty, pushWanted = true, true
        else
            SyncState.PushNow(false)
        end
        return
    end
end

function SyncState.Init()
    thott_bot_chat_sync = thott_bot_chat_sync or {}
    local frame = CreateFrame("Frame")
    for _, ev in ipairs({
        "PLAYER_ENTERING_WORLD",
        "PLAYER_LOGOUT",
        "PLAYER_EQUIPMENT_CHANGED",
        "BANKFRAME_OPENED",
        "BANKFRAME_CLOSED",
        "PLAYERBANKSLOTS_CHANGED",
        "MAIL_SHOW",
        "MAIL_INBOX_UPDATE",
        "MAIL_CLOSED",
        "OWNED_AUCTIONS_UPDATED",
        "AUCTION_OWNED_LIST_UPDATE",
        "TRADE_SKILL_SHOW",
        "CRAFT_SHOW",
        "PLAYER_REGEN_ENABLED",
    }) do
        pcall(frame.RegisterEvent, frame, ev)
    end
    frame:SetScript("OnEvent", onEvent)
    if RequestRaidInfo then
        pcall(RequestRaidInfo)
    end
    SyncState.Capture(false)
end
