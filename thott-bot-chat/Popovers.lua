local _, T = ...

local Kit, Format, Store, Actions = T.Kit, T.Format, T.Store, T.Actions
local Popovers = {}
T.Popovers = Popovers

local ONOFF = { { value = false, label = "Off" }, { value = true, label = "On" } }
local HISTORY = { { value = "off", label = "Off" }, { value = "24h", label = "24h" }, { value = "7d", label = "7d" } }
local SCALE, OPACITY = { 75, 150 }, { 50, 100 }
local APP_LABELS = {
    codex = "Codex",
    claude = "Claude Code",
    hermes = "Hermes",
    gemini = "Gemini",
    opencode = "OpenCode",
    copilot = "Copilot",
    goose = "Goose",
    kiro = "Kiro",
    cline = "Cline",
    droid = "Droid",
}

local function availableApps()
    local list, seen = {}, {}
    for _, model in ipairs(Store.models) do
        local id = Actions.Agent(model)
        if not seen[id] then
            seen[id] = true
            table.insert(list, { value = id, label = APP_LABELS[id] or (id:gsub("^%l", string.upper)) })
        end
    end
    return list
end

local PRICE_OPTIONS = {
    { key = "buyout", label = "Buyout Price" },
    { key = "stack", label = "Stack Total" },
    { key = "qty", label = "Listed Count" },
    { key = "vendor", label = "Better at Vendor" },
    { key = "disenchant", label = "Disenchant Value" },
}

local function stepped(value, range)
    return math.min(range[2], math.max(range[1], math.floor(value * 20 + 0.5) * 5))
end

function Popovers.Settle()
    T.settings.scale = stepped(T.settings.scale, SCALE) / 100
    T.settings.opacity = stepped(T.settings.opacity, OPACITY) / 100
end

local function setting(parent, label, control, y)
    local text = Kit.Text(parent, "t-ui", "ink")
    text:SetPoint("TOPLEFT", Kit.space["space-3"], -y)
    text:SetHeight(Kit.size.control)
    text:SetJustifyV("MIDDLE")
    text:SetText(label)
    control:SetPoint("TOPRIGHT", -Kit.space["space-3"], -y)
    control:SetWidth(160)
    return text
end

local function stagger(rows)
    for index, regions in ipairs(rows) do
        for _, region in ipairs(regions) do
            if region:IsShown() then
                Kit.Fade(region, Kit.Stagger(index))
            end
        end
    end
end

function Popovers.Settings(owner, handlers)
    local popover = Kit.Popover(owner)
    popover:SetPoint("TOPRIGHT", owner, "BOTTOMRIGHT", 0, -Kit.space["space-1"])
    local function slider(key, range, apply, live)
        local control = Kit.Slider(popover, range[1], range[2], 5, function(value)
            T.settings[key] = value / 100
            apply()
        end, live)
        return control, function() control:SetValue(stepped(T.settings[key], range)) end
    end
    local function switch(key, apply)
        local control = Kit.Segmented(popover, ONOFF, function(value)
            T.settings[key] = value
            if apply then
                apply()
            end
        end)
        return control, function() control:SetValue(T.settings[key]) end
    end
    local controls = {
        { "Scale", slider("scale", SCALE, handlers.scale) },
        { "Opacity", slider("opacity", OPACITY, handlers.opacity, true) },
        false,
        { "Alert in Chat", switch("alertChat") },
        { "Alert Sound", switch("alertSound") },
        { "Minimap Button", switch("minimap", T.Alerts.Refresh) },
        false,
        { "Auction Prices", (function()
            local control = Kit.Segmented(popover, ONOFF, function(value)
                T.settings.prices.enabled = value
            end)
            return control, function() control:SetValue(T.settings.prices.enabled) end
        end)() },
    }
    local y, widest, syncs, rows = Kit.space["space-2"], 0, {}, {}
    local rowGap = Kit.space["space-1"]
    local divPad = Kit.space["space-3"]
    for _, spec in ipairs(controls) do
        if spec then
            local text = setting(popover, spec[1], spec[2], y)
            widest = math.max(widest, text:GetUnboundedStringWidth())
            table.insert(syncs, spec[3])
            table.insert(rows, { text, spec[2] })
            y = y + Kit.size.control + rowGap
        else
            -- Strip the previous row's trailing gap so the divider sits symmetrically with divPad above and below.
            y = y - rowGap + divPad
            Kit.Groove(popover, y, Kit.space["space-3"])
            y = y + 2 + divPad
        end
    end
    popover:SetSize(widest + 160 + 3 * Kit.space["space-3"], y - rowGap + Kit.space["space-2"])
    function popover:Toggle()
        if self:IsShown() then
            Kit.Leave(self)
        else
            for _, sync in ipairs(syncs) do
                sync()
            end
            Kit.Rise(self)
            stagger(rows)
        end
    end
    popover:HookScript("OnShow", function() owner:SetHeld(true) end)
    popover:HookScript("OnHide", function() owner:SetHeld(false) end)
    return popover
end

function Popovers.Parts(owner, handlers)
    local width = 272
    local popover = Kit.Popover(owner)
    popover:SetPoint("BOTTOMLEFT", owner, "TOPLEFT", -Kit.space["space-3"], Kit.space["space-1"])
    local heading = Kit.Text(popover, "t-ui-strong", "ink")
    heading:SetPoint("TOPLEFT", Kit.space["space-3"], -Kit.space["space-2"])
    heading:SetHeight(Kit.size.control)
    heading:SetJustifyV("MIDDLE")
    heading:SetText("Game Details")
    local function anyContextOn()
        for _, part in ipairs(T.Context.parts) do
            if T.settings.context[part.key] then
                return true
            end
        end
        return false
    end
    local switch = Kit.Segmented(popover, ONOFF, function(value)
        T.settings.extras = value
        if value and not anyContextOn() then
            for _, part in ipairs(T.Context.parts) do
                T.settings.context[part.key] = true
            end
        end
        handlers.refresh()
    end)
    switch:SetPoint("TOPRIGHT", -Kit.space["space-3"], -Kit.space["space-2"])
    switch:SetWidth(80)
    local helper = Kit.Text(popover, "t-meta", "ink-3")
    helper:SetPoint("TOPLEFT", Kit.space["space-3"], -(Kit.space["space-2"] + Kit.size.control + Kit.space["space-1"]))
    helper:SetPoint("RIGHT", -Kit.space["space-3"], 0)
    helper:SetText("Include live details from WoW with each message.")
    local y = Kit.space["space-2"] + Kit.size.control + Kit.space["space-1"] + Kit.space["space-4"] + Kit.space["space-2"]
    Kit.Groove(popover, y, Kit.space["space-3"])
    y = y + 2 + Kit.space["space-2"]
    local parts, rows = {}, { { heading, switch, helper } }
    for _, part in ipairs(T.Context.parts) do
        local button = Kit.Option(popover, function()
            T.settings.context[part.key] = not T.settings.context[part.key]
            handlers.refresh()
        end, part.desc)
        button:SetPoint("TOPLEFT", Kit.space["space-3"], -y)
        button:SetPoint("RIGHT", -Kit.space["space-3"], 0)
        button.part = part
        table.insert(parts, button)
        table.insert(rows, { button })
        y = y + button:GetHeight()
    end
    y = y + Kit.space["space-2"]
    Kit.Groove(popover, y, Kit.space["space-3"])
    y = y + 2 + Kit.space["space-2"]
    local show = Kit.Key(popover, "Preview")
    show:SetPoint("TOPLEFT", Kit.space["space-3"], -y)
    show:SetScript("OnClick", function()
        popover:Hide()
        handlers.preview()
    end)
    local all = Kit.Link(popover, "t-meta", "ink-3", "ink-2")
    all:SetPoint("RIGHT", -Kit.space["space-3"], 0)
    all:SetPoint("TOP", show, "TOP")
    all:SetHeight(Kit.size.control)
    all:SetScript("OnClick", function(self)
        for _, part in ipairs(T.Context.parts) do
            T.settings.context[part.key] = self.on
        end
        handlers.refresh()
    end)
    table.insert(rows, { show, all })
    popover:SetSize(width, y + Kit.size.control + Kit.space["space-3"])
    function popover:Refresh()
        local extras, any = T.settings.extras, false
        switch:SetValue(extras)
        Kit.Paint(helper, extras and "ink-3" or "line-strong")
        for _, button in ipairs(parts) do
            local on = T.settings.context[button.part.key]
            button:Set(button.part.label, on, extras)
            any = any or on
        end
        show:SetEnabled(extras)
        all:SetShown(extras)
        all.on = not any
        all:SetLabel(any and "Clear All" or "Select All")
    end
    function popover:Toggle()
        if self:IsShown() then
            Kit.Leave(self)
        else
            self:Refresh()
            Kit.Rise(self)
            stagger(rows)
        end
    end
    return popover
end

local function effortShort(effort)
    if effort == "medium" then
        return "Med"
    elseif effort == "xhigh" then
        return "XHigh"
    end
    return (effort:gsub("^%l", string.upper))
end

local function lead(agent)
    local fallback
    for _, model in ipairs(Store.models) do
        if Actions.Agent(model) == agent then
            if model.default then
                return model
            end
            fallback = fallback or model
        end
    end
    return fallback
end

local function splitModels(agent)
    local all, explicit = {}, false
    for _, model in ipairs(Store.models) do
        if Actions.Agent(model) == agent then
            table.insert(all, model)
            if model.overflow then
                explicit = true
            end
        end
    end
    local primary, overflow = {}, {}
    for index, model in ipairs(all) do
        if (explicit and model.overflow) or (not explicit and index > 4) then
            table.insert(overflow, model)
        else
            table.insert(primary, model)
        end
    end
    return primary, overflow
end

function Popovers.Picker(composer, getThread)
    local inset = Kit.space["space-3"]
    local width = 248
    local flyWidth = 160
    local popover = Kit.Popover(composer, { composer.choice, composer.aboutHit })
    popover:SetPoint("BOTTOMRIGHT", composer.choice, "TOPRIGHT", inset, Kit.space["space-1"])
    popover:SetWidth(width)
    popover.rows = {}
    popover.subRows = {}
    popover.flyRows = {}
    popover.grooves = {}
    popover.appKey = ""
    popover.effortKey = ""

    local function sectionLabel(text)
        local label = Kit.Text(popover, "t-meta", "ink-3")
        label:SetHeight(20)
        label:SetJustifyV("MIDDLE")
        label:SetText(text)
        return label
    end
    popover.modelLabel = sectionLabel("MODEL")
    popover.effortLabel = sectionLabel("EFFORT")
    popover.project = sectionLabel("PROJECT")

    local flyout = Kit.Panel(CreateFrame("Frame", nil, popover), "surface-2")
    Kit.InnerRim(flyout)
    flyout:SetFrameStrata("DIALOG")
    flyout:SetFrameLevel(popover:GetFrameLevel() + 10)
    flyout:SetClampedToScreen(true)
    flyout:EnableMouse(true)
    flyout:SetWidth(flyWidth)
    flyout:Hide()
    popover.flyout = flyout

    local function closeFlyout()
        flyout:Hide()
        for _, sub in ipairs(popover.subRows) do
            sub:SetExpanded(false)
        end
    end
    popover:HookScript("OnHide", closeFlyout)

    local function openFlyout(trigger, items)
        for _, sub in ipairs(popover.subRows) do
            sub:SetExpanded(sub == trigger)
        end
        local fy = Kit.space["space-1"]
        for i, item in ipairs(items) do
            local btn = popover.flyRows[i] or Kit.MenuRow(flyout, function(self)
                self.choose()
                closeFlyout()
                popover:Fill()
            end)
            popover.flyRows[i] = btn
            btn:ClearAllPoints()
            btn:SetPoint("TOPLEFT", 0, -fy)
            btn:SetPoint("RIGHT")
            btn:Set(Format.Escape(item.label), item.on)
            btn.choose = item.onClick
            btn:Show()
            fy = fy + Kit.size.control
        end
        for extra = #items + 1, #popover.flyRows do
            popover.flyRows[extra]:Hide()
        end
        flyout:SetHeight(fy + Kit.space["space-1"])
        flyout:ClearAllPoints()
        local scale = popover:GetEffectiveScale()
        local uiScale = UIParent and UIParent:GetEffectiveScale() or 1
        local right = (popover:GetRight() or 0) * scale
        local screenRight = (UIParent and UIParent:GetRight() or 1366) * uiScale
        if right > 0 and right + (flyWidth + 12) * scale > screenRight then
            flyout:SetPoint("BOTTOMRIGHT", trigger, "BOTTOMLEFT", -Kit.space["space-1"], -Kit.space["space-1"])
        else
            flyout:SetPoint("BOTTOMLEFT", trigger, "BOTTOMRIGHT", Kit.space["space-1"], -Kit.space["space-1"])
        end
        flyout:Show()
    end

    local rowIndex, subIndex, grooveIndex = 0, 0, 0
    local function grooveAt(y)
        grooveIndex = grooveIndex + 1
        local pair = popover.grooves[grooveIndex]
        if not pair then
            local top, bot = Kit.Groove(popover, y, 0)
            pair = { top = top, bot = bot }
            popover.grooves[grooveIndex] = pair
        else
            pair.top.offset, pair.bot.offset = y, y + 1
            pair.top:Show()
            pair.bot:Show()
            Kit.Snap()
        end
        return y + 2
    end

    local function option(label, on, onClick, y)
        rowIndex = rowIndex + 1
        local button = popover.rows[rowIndex] or Kit.MenuRow(popover, function(self)
            self.choose()
            closeFlyout()
            popover:Fill()
        end)
        popover.rows[rowIndex] = button
        button:ClearAllPoints()
        button:SetPoint("TOPLEFT", 0, -y)
        button:SetPoint("RIGHT")
        button:Set(Format.Escape(label), on)
        button.choose = onClick
        button.onHover = closeFlyout
        button:Show()
        return y + Kit.size.control
    end

    local function subTrigger(label, pickedLabel, items, y)
        subIndex = subIndex + 1
        local button = popover.subRows[subIndex] or Kit.MenuRow(popover, function(self)
            if flyout:IsShown() and self.expanded then
                closeFlyout()
            else
                openFlyout(self, self.items)
            end
        end, true)
        popover.subRows[subIndex] = button
        button:ClearAllPoints()
        button:SetPoint("TOPLEFT", 0, -y)
        button:SetPoint("RIGHT")
        button.items = items
        button.onHover = function(self) openFlyout(self, self.items) end
        button:Set(Format.Escape(label), false, pickedLabel and Format.Escape(pickedLabel) or nil)
        button:Show()
        return y + Kit.size.control
    end

    function popover:Fill()
        closeFlyout()
        local thread = getThread and getThread() or nil
        local pick = thread and Actions.ThreadChoice(thread) or Actions.Choice()
        local agent = thread and (thread.agent or "codex") or (pick.model and Actions.Agent(pick.model) or "codex")
        local apps = availableApps()
        local showApps = not thread and #apps > 1
        local key = ""
        for _, a in ipairs(apps) do
            key = key .. a.value .. ","
        end
        if showApps and key ~= self.appKey then
            if self.app then
                self.app:Hide()
            end
            self.app = Kit.Segmented(popover, apps, function(nextAgent)
                local model = lead(nextAgent)
                if model then
                    Actions.Choose("model", model.id)
                end
                popover:Fill()
            end)
            self.app:SetPoint("TOPLEFT", inset, -Kit.space["space-2"])
            self.app:SetPoint("RIGHT", -inset, 0)
            self.appKey = key
        end
        if self.app then
            self.app:SetShown(showApps)
            if showApps then
                self.app:SetValue(agent)
            end
        end

        rowIndex, subIndex, grooveIndex = 0, 0, 0
        local y = Kit.space["space-2"]
        if showApps then
            y = y + Kit.size.control + Kit.space["space-1"]
            y = grooveAt(y) + Kit.space["space-1"]
        end

        self.modelLabel:ClearAllPoints()
        self.modelLabel:SetPoint("TOPLEFT", inset, -y)
        y = y + 20

        local primaryModels, overflowModels = splitModels(agent)
        local function pickModel(modelID)
            if thread then
                Actions.ChooseForThread(thread, "model", modelID)
            else
                Actions.Choose("model", modelID)
            end
        end
        for _, model in ipairs(primaryModels) do
            local selectedModel = (pick.model and model == pick.model) or (pick.modelID == model.id)
            y = option(model.label, selectedModel, function() pickModel(model.id) end, y)
        end
        if #overflowModels > 0 then
            local flyItems, pickedOverflow = {}, nil
            for _, model in ipairs(overflowModels) do
                local selectedModel = (pick.model and model == pick.model) or (pick.modelID == model.id)
                if selectedModel then
                    pickedOverflow = model.label
                end
                table.insert(flyItems, {
                    label = model.label,
                    on = selectedModel,
                    onClick = function() pickModel(model.id) end,
                })
            end
            y = subTrigger("More Models", pickedOverflow, flyItems, y)
        end

        local efforts = pick.model and pick.model.efforts or {}
        local hasEfforts = #efforts > 0
        self.effortLabel:SetShown(hasEfforts)
        if hasEfforts then
            y = y + Kit.space["space-1"]
            y = grooveAt(y) + Kit.space["space-1"]
            self.effortLabel:ClearAllPoints()
            self.effortLabel:SetPoint("TOPLEFT", inset, -y)
            y = y + 20
            local eKey = table.concat(efforts, ",")
            if eKey ~= self.effortKey then
                if self.effortControl then
                    self.effortControl:Hide()
                end
                local eOpts = {}
                for _, effort in ipairs(efforts) do
                    table.insert(eOpts, { value = effort, label = effortShort(effort) })
                end
                self.effortControl = Kit.Segmented(popover, eOpts, function(val)
                    local cur = getThread and getThread() or nil
                    if cur then
                        Actions.ChooseForThread(cur, "effort", val)
                    else
                        Actions.Choose("effort", val)
                    end
                    popover:Fill()
                end)
                self.effortKey = eKey
            end
            self.effortControl:ClearAllPoints()
            self.effortControl:SetPoint("TOPLEFT", inset, -y)
            self.effortControl:SetPoint("RIGHT", -inset, 0)
            self.effortControl:SetValue(pick.effort or efforts[1])
            self.effortControl:Show()
            y = y + Kit.size.control + Kit.space["space-1"]
        elseif self.effortControl then
            self.effortControl:Hide()
        end

        local showProjects = not thread and #Store.projects > 0
        self.project:SetShown(showProjects)
        if showProjects then
            y = grooveAt(y) + Kit.space["space-1"]
            self.project:ClearAllPoints()
            self.project:SetPoint("TOPLEFT", inset, -y)
            y = y + 20
            local overflowProjects, pickedProject = {}, nil
            for i, project in ipairs(Store.projects) do
                if i <= 4 then
                    y = option(project.label, project == pick.project, function() Actions.Choose("cwd", project.cwd) end, y)
                else
                    if project == pick.project then
                        pickedProject = project.label
                    end
                    table.insert(overflowProjects, {
                        label = project.label,
                        on = project == pick.project,
                        onClick = function() Actions.Choose("cwd", project.cwd) end,
                    })
                end
            end
            if #overflowProjects > 0 then
                y = subTrigger("More Projects", pickedProject, overflowProjects, y)
            end
        end

        for extra = rowIndex + 1, #self.rows do
            self.rows[extra]:Hide()
        end
        for extra = subIndex + 1, #self.subRows do
            self.subRows[extra]:Hide()
        end
        for extra = grooveIndex + 1, #self.grooves do
            self.grooves[extra].top:Hide()
            self.grooves[extra].bot:Hide()
        end
        self:SetHeight(y + Kit.space["space-2"])
    end
    function popover:Toggle()
        if self:IsShown() then
            Kit.Leave(self)
        else
            self:Fill()
            Kit.Rise(self)
            local rows = {}
            if self.app and self.app:IsShown() then
                table.insert(rows, { self.app })
            end
            for _, button in ipairs(self.rows) do
                if button:IsShown() then table.insert(rows, { button }) end
            end
            for _, button in ipairs(self.subRows) do
                if button:IsShown() then table.insert(rows, { button }) end
            end
            if self.effortControl and self.effortControl:IsShown() then
                table.insert(rows, { self.effortControl })
            end
            stagger(rows)
        end
    end
    return popover
end

local function sheet(text)
    local lines, held = {}, nil
    for line in text:gmatch("[^\n]+") do
        local key, value = line:match("^(%S[^:]*):%s?(.*)$")
        if key and value == "" then
            held = key
        else
            table.insert(lines, { key = key or held, first = key ~= nil or held ~= nil, value = key and value or strtrim(line) })
            held = nil
        end
    end
    return lines
end

function Popovers.Preview(parent, anchor)
    local preview = Kit.Panel(CreateFrame("Frame", nil, parent), "surface-2")
    Kit.InnerRim(preview)
    preview:SetPoint("TOPLEFT", anchor, "TOPLEFT", Kit.space["space-3"], -Kit.space["space-3"])
    preview:SetPoint("BOTTOMRIGHT", parent, "BOTTOMRIGHT", -Kit.space["space-3"] - 1, Kit.space["space-3"] + 1)
    preview:SetFrameLevel(parent:GetFrameLevel() + 20)
    preview:EnableMouse(true)
    local heading = Kit.Text(preview, "t-ui-strong", "ink")
    heading:SetPoint("TOPLEFT", Kit.space["space-3"], -Kit.space["space-3"])
    heading:SetText("Game Details Preview")
    local close = Kit.Tool(preview, "close", function() Kit.Leave(preview) end)
    close:SetPoint("TOPRIGHT", -Kit.space["space-1"], -Kit.space["space-1"])
    local empty = Kit.Text(preview, "t-meta", "ink-3")
    empty:SetPoint("TOPLEFT", Kit.space["space-3"], -(Kit.space["space-3"] + Kit.size.control))
    empty:SetPoint("RIGHT", -Kit.space["space-3"], 0)
    empty:SetWordWrap(true)
    empty:Hide()
    local scroll = Kit.Scroll(preview)
    scroll:SetPoint("TOPLEFT", Kit.space["space-3"], -(Kit.space["space-3"] + Kit.size.control))
    scroll:SetPoint("BOTTOMRIGHT", -Kit.space["space-3"], Kit.space["space-3"])
    local rows = {}
    local id = "|c" .. Kit.Hex("ink-3") .. "%1|r"
    function preview:Open()
        local lines = sheet(T.Context.Text() or "")
        local anyOn = false
        for _, part in ipairs(T.Context.parts) do
            if T.settings.context[part.key] then
                anyOn = true
                break
            end
        end
        empty:SetShown(#lines == 0)
        scroll:SetShown(#lines > 0)
        if #lines == 0 then
            empty:SetText(anyOn
                and "Nothing active right now. Target something or open a quest, loot, vendor or trainer window to preview it."
                or "No options turned on. Turn on at least one item to preview what gets sent.")
            Kit.Rise(self)
            return
        end
        local column = 0
        for index, line in ipairs(lines) do
            local row = rows[index]
            if not row then
                row = CreateFrame("Frame", nil, scroll.child)
                row.rule = Kit.Hairline(row, "line", "TOP")
                row.key = Kit.Text(row, "t-meta", "ink-3")
                row.value = Kit.Text(row, "t-meta", "ink")
                rows[index] = row
            end
            row.key:SetText(line.first and Format.Escape(line.key or "") or "")
            column = math.max(column, row.key:GetUnboundedStringWidth())
        end
        local width, y = scroll:GetWidth(), 0
        scroll.child:SetWidth(width)
        for index, line in ipairs(lines) do
            local row = rows[index]
            local start = line.first and index > 1
            local top = start and Kit.space["space-1"] + Kit.space["space-1"] / 2 or Kit.space["space-1"] / 2
            y = y + (start and Kit.space["space-1"] or 0)
            row.rule:SetShown(start)
            row.value:SetWidth(width - column - Kit.space["space-3"])
            row.value:SetText((Format.Escape(line.value):gsub("(%(?%a+:%d+%)?)", id)))
            Kit.Place(row.key, row, 0, top)
            Kit.Place(row.value, row, column + Kit.space["space-3"], top)
            local height = top + Kit.TextHeight(row.value) + Kit.space["space-1"] / 2
            row:ClearAllPoints()
            row:SetPoint("TOPLEFT", 0, -y)
            row:SetPoint("RIGHT")
            row:SetHeight(height)
            row:Show()
            y = y + height
        end
        for index = #lines + 1, #rows do
            rows[index]:Hide()
        end
        scroll.child:SetHeight(y)
        scroll:ScrollTo(0, true)
        Kit.Rise(self)
        for index = 1, #lines do
            Kit.Fade(rows[index], Kit.Stagger(index))
        end
    end
    preview:Hide()
    return preview
end

function Popovers.Menu(owner)
    local width = 264
    local pad = Kit.space["space-3"]
    local popover = Kit.Popover(owner)
    popover:SetParent(UIParent)
    popover:SetFrameStrata("DIALOG")

    local y = Kit.space["space-3"]
    local mark = Kit.Mark(popover, "mark-foot")
    mark:SetPoint("TOPLEFT", pad, -y - 2)
    local title = Kit.Text(popover, "t-title", "ink")
    title:SetPoint("LEFT", mark, "RIGHT", 6, 0)
    title:SetHeight(20)
    title:SetJustifyV("MIDDLE")
    title:SetText("thott.bot")

    local syncLine = Kit.Text(popover, "t-meta", "ink-3")
    syncLine:SetPoint("TOPLEFT", pad, -(y + 22))
    syncLine:SetHeight(Kit.space["space-4"])
    syncLine:SetJustifyV("MIDDLE")

    local syncingBaseline, syncingUntil, syncingToken = nil, 0, 0
    local syncBtn = Kit.Key(popover, "Sync Now")
    syncBtn:SetPoint("TOPRIGHT", -pad, -y)
    syncBtn:SetScript("OnClick", function()
        if T.SyncState and T.SyncState.PushNow(true) then
            if T.Sync and T.Sync.ChatAvailable and T.Sync.ChatAvailable() then
                syncingBaseline = Store.syncedAt or 0
                syncingUntil = time() + 6
                syncingToken = syncingToken + 1
                local token = syncingToken
                syncLine:SetText("Syncing…")
                if C_Timer and C_Timer.After then
                    -- Poll Payload.lua explicitly so muted clients (unsignalled mode) still pick up the server ack.
                    for _, wait in ipairs({ 1.5, 3.5 }) do
                        C_Timer.After(wait, function()
                            if syncingToken == token and syncingBaseline ~= nil and (Store.syncedAt or 0) <= syncingBaseline and T.Sync and T.Sync.Now then
                                T.Sync.Now()
                            end
                        end)
                    end
                    C_Timer.After(6, function()
                        if syncingToken == token and syncingBaseline ~= nil then
                            syncingBaseline = nil
                            if popover:IsShown() then
                                popover:Refresh()
                            end
                        end
                    end)
                end
                return
            end
        end
        popover:Refresh()
    end)

    local appNote = Kit.Text(popover, "t-meta", "ink-2")
    appNote:SetPoint("TOPLEFT", pad, -(y + 22 + Kit.space["space-4"] + Kit.space["space-1"]))
    appNote:SetWidth(width - 2 * pad)
    appNote:SetWordWrap(true)
    appNote:SetText("Install the free thott.bot app at thott.bot/addon for hourly auction prices and live sync.")
    appNote:Hide()

    local body = CreateFrame("Frame", nil, popover)
    body:SetPoint("TOPLEFT", 0, -(y + 22 + Kit.space["space-4"] + Kit.space["space-2"]))
    body:SetPoint("RIGHT")
    local baseTop = y + 22 + Kit.space["space-4"] + Kit.space["space-2"]

    local by = 0
    Kit.Groove(body, by, pad)
    by = by + Kit.space["space-2"] + 2

    local priceHeading = Kit.Text(body, "t-ui", "ink")
    priceHeading:SetPoint("TOPLEFT", pad, -by)
    priceHeading:SetHeight(Kit.size.control)
    priceHeading:SetJustifyV("MIDDLE")
    priceHeading:SetText("Auction Prices")

    local priceSwitch = Kit.Segmented(body, ONOFF, function(value)
        T.settings.prices.enabled = value
        popover:Refresh()
    end)
    priceSwitch:SetPoint("TOPRIGHT", -pad, -by)
    priceSwitch:SetWidth(120)
    by = by + Kit.size.control + Kit.space["space-1"]

    local histLabel = Kit.Text(body, "t-ui", "ink")
    histLabel:SetPoint("TOPLEFT", pad, -by)
    histLabel:SetHeight(Kit.size.control)
    histLabel:SetJustifyV("MIDDLE")
    histLabel:SetText("Price History")

    local histSwitch = Kit.Segmented(body, HISTORY, function(value)
        T.settings.prices.history = value
    end)
    histSwitch:SetPoint("TOPRIGHT", -pad, -by)
    histSwitch:SetWidth(120)
    by = by + Kit.size.control + Kit.space["space-2"]
    Kit.Groove(body, by, pad)
    by = by + 2 + Kit.space["space-2"]

    local priceOptions = {}
    local rows = { { mark, title, syncLine, syncBtn, appNote }, { priceHeading, priceSwitch }, { histLabel, histSwitch } }
    for _, spec in ipairs(PRICE_OPTIONS) do
        local opt = Kit.Option(body, function()
            T.settings.prices[spec.key] = not T.settings.prices[spec.key]
            popover:Refresh()
        end)
        opt:SetPoint("TOPLEFT", pad, -by)
        opt:SetPoint("RIGHT", -pad, 0)
        opt.spec = spec
        table.insert(priceOptions, opt)
        table.insert(rows, { opt })
        by = by + Kit.size.control
    end

    by = by + Kit.space["space-2"]
    Kit.Groove(body, by, pad)
    by = by + 2 + Kit.space["space-2"]

    local miniLabel = Kit.Text(body, "t-ui", "ink")
    miniLabel:SetPoint("TOPLEFT", pad, -by)
    miniLabel:SetHeight(Kit.size.control)
    miniLabel:SetJustifyV("MIDDLE")
    miniLabel:SetText("Minimap Button")

    local miniSwitch = Kit.Segmented(body, ONOFF, function(value)
        T.settings.minimap = value
        T.Alerts.Refresh()
    end)
    miniSwitch:SetPoint("TOPRIGHT", -pad, -by)
    miniSwitch:SetWidth(120)
    by = by + Kit.size.control + 2

    local hint = Kit.Text(body, "t-meta", "ink-3")
    hint:SetPoint("TOPLEFT", pad, -by)
    by = by + Kit.space["space-4"] + Kit.space["space-2"]
    body:SetHeight(by)

    table.insert(rows, { miniLabel, miniSwitch, hint })
    popover:SetSize(width, baseTop + by)

    function popover:Refresh()
        local cfg = T.settings.prices
        local chatOn = T.Sync and T.Sync.ChatAvailable and T.Sync.ChatAvailable()
        local needsApp = not Store.received and not (thott_bot_prices and thott_bot_prices.p)
        if syncingBaseline ~= nil and ((Store.syncedAt or 0) > syncingBaseline or time() >= syncingUntil) then
            syncingBaseline = nil
        end
        if syncingBaseline ~= nil then
            syncLine:SetText("Syncing…")
        else
            syncLine:SetText(Format.SyncStatus(Store.syncedAt, T.SyncState and T.SyncState.LastAt()))
        end
        appNote:SetShown(needsApp)
        local extra = needsApp and (Kit.TextHeight(appNote) + Kit.space["space-2"]) or 0
        body:ClearAllPoints()
        body:SetPoint("TOPLEFT", 0, -(baseTop + extra))
        body:SetPoint("RIGHT")
        self:SetSize(width, baseTop + extra + by)
        priceSwitch:SetValue(cfg.enabled)
        histSwitch:SetValue(cfg.history or "7d")
        for _, opt in ipairs(HISTORY) do
            histSwitch:SetOptionEnabled(opt.value, cfg.enabled)
        end
        Kit.Paint(histLabel, cfg.enabled and "ink" or "line-strong")
        for _, opt in ipairs(priceOptions) do
            local optEnabled = cfg.enabled
            if opt.spec.key == "stack" then
                optEnabled = cfg.enabled and cfg.buyout
            end
            opt:Set(opt.spec.label, cfg[opt.spec.key], optEnabled)
        end
        miniSwitch:SetValue(T.settings.minimap)
        hint:SetText(chatOn and "Type /tb to open chat anytime." or "Type /tb to reopen this menu anytime.")
    end

    function popover:OpenAt(anchor)
        self:ClearAllPoints()
        if anchor and anchor:IsShown() then
            self:SetPoint("TOPRIGHT", anchor, "BOTTOMRIGHT", 0, -Kit.space["space-2"])
        else
            self:SetPoint("TOPRIGHT", Minimap, "BOTTOMRIGHT", 0, -Kit.space["space-2"])
        end
        self:Refresh()
        Kit.Rise(self)
        stagger(rows)
    end

    function popover:Toggle(anchor)
        if self:IsShown() then
            Kit.Leave(self)
        else
            self:OpenAt(anchor)
        end
    end

    T.On("StoreChanged", function()
        if popover:IsShown() then
            popover:Refresh()
        end
    end)

    return popover
end

function Popovers.Copy(parent)
    local box = Kit.Panel(CreateFrame("Frame", nil, parent), "surface-2")
    Kit.InnerRim(box)
    box:SetSize(340, 176)
    box:SetPoint("CENTER")
    box:SetFrameLevel(parent:GetFrameLevel() + 25)
    box:EnableMouse(true)
    local heading = Kit.Text(box, "t-ui-strong", "ink")
    heading:SetPoint("TOPLEFT", Kit.space["space-3"], -Kit.space["space-3"])
    heading:SetText("Press Ctrl+C to copy")
    local close = Kit.Tool(box, "close", function() Kit.Leave(box) end)
    close:SetPoint("TOPRIGHT", -Kit.space["space-1"], -Kit.space["space-1"])
    local recess = Kit.Recess(CreateFrame("Frame", nil, box))
    recess:SetPoint("TOPLEFT", Kit.space["space-3"], -(Kit.space["space-3"] + Kit.size.control))
    recess:SetPoint("BOTTOMRIGHT", -Kit.space["space-3"], Kit.space["space-3"])
    local edit = CreateFrame("EditBox", nil, recess)
    edit:SetMultiLine(true)
    edit:SetAutoFocus(false)
    edit:SetFontObject(Kit.Font("t-meta"))
    edit:SetTextColor(Kit.Color("ink"))
    edit:SetPoint("TOPLEFT", Kit.space["space-2"], -Kit.space["space-2"])
    edit:SetPoint("BOTTOMRIGHT", -Kit.space["space-2"], Kit.space["space-2"])
    edit:SetScript("OnEscapePressed", function() Kit.Leave(box) end)
    box.edit = edit
    function box:Open(text)
        edit:SetText(text or "")
        Kit.Rise(self)
        edit:SetFocus()
        edit:HighlightText()
    end
    box:Hide()
    return box
end
