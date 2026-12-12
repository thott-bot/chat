local _, T = ...

local Transport = { session = "s" .. time() }
T.Transport = Transport

local VERSION = 4
local SLOTS = 1024
local BITS = 256
local HEADER = 4
local WORDS = (BITS / 8 - HEADER) / 2
local FRAME_SECONDS = 0.04
local MAX_ID = 4095
-- helper/fountain.go makes the same repair rows from the same generator.
local MODULUS, MULTIPLIER, START = 2147483647, 48271, 2 ^ 30
-- A round of frames carries what the app needs through LOSS of its frames, plus MARGIN repair frames: random rows
-- leave the app short about 1 time in 2 ^ MARGIN. When it is still short, its payload says so and asks for a top-up.
local LOSS, MARGIN = 0.1, 8

-- A payload loaded this long after a packet went out, without its ack, settles it as not delivered.
local ACK_WINDOW = 2

-- The client writes its log to disk in blocks of about 96 KiB. LOG_PADS lines of LOG_PAD after a packet's lines fill a
-- block, so the packet reaches Logs/General.log at once. A line carries LOG_BYTES of the packet in base32, and no
-- line is longer than 1000 characters.
local LOG_BYTES = 600
local LOG_PAD, LOG_PADS = "TBCP" .. string.rep("0", 996), 100
local BASE32 = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"

local bits = {}
for index = 1, BITS do
    bits[index] = string.format("thott-bot-chat-bit-%03d", index)
end

local slot, seq, tags = 1, 0, time() % 256
local queue, waiting, settled, shown = {}, {}, {}, {}
local ticker
-- True once the app read this UI session's packets from the client's log: a packet then goes out there alone. Nil
-- once the app missed one: the log is not written again in this UI session.
local logLane = false
local saves, saveTime, logTime = 0, 0, 0

local function clock()
    return debugprofilestop and debugprofilestop() or 0
end

local function round(blocks)
    return math.ceil(blocks / (1 - LOSS)) + MARGIN
end

local step

local function show(bytes)
    local started = clock()
    for byte = 1, #bytes do
        local value = bytes[byte]
        for place = 0, 7 do
            local index = (byte - 1) * 8 + place + 1
            local on = math.floor(value / 2 ^ (7 - place)) % 2 == 1
            if shown[index] ~= on then
                if on then
                    C_AddOns.EnableAddOn(bits[index])
                else
                    C_AddOns.DisableAddOn(bits[index])
                end
                shown[index] = on
            end
        end
    end
    C_AddOns.SaveAddOns()
    saves, saveTime = saves + 1, saveTime + clock() - started
end

-- A repair frame is the XOR of the blocks its row picks: the generator's next 16 bits per 16 blocks.
local function repair(packet)
    local sum = {}
    for word = 1, WORDS do
        sum[word] = 0
    end
    local x = packet.x
    for first = 1, packet.n, 16 do
        x = (x * MULTIPLIER) % MODULUS
        local row = math.floor(x / 32768)
        for index = first, math.min(first + 15, packet.n) do
            if row % 2 == 1 then
                local block = packet.blocks[index]
                for word = 1, WORDS do
                    sum[word] = bit.bxor(sum[word], block[word])
                end
            end
            row = math.floor(row / 2)
        end
    end
    packet.x = x
    return sum
end

local function frame(packet, id, words)
    local bytes = { packet.tag, math.floor(packet.n / 16), packet.n % 16 * 16 + math.floor(id / 256), id % 256 }
    for word = 1, WORDS do
        bytes[HEADER + word * 2 - 1] = math.floor(words[word] / 256)
        bytes[HEADER + word * 2] = words[word] % 256
    end
    return bytes
end

local function send(packet)
    table.insert(queue, packet)
    ticker = ticker or C_Timer.NewTicker(FRAME_SECONDS, step)
end

-- The oldest packet with blocks left goes first, then repair frames, oldest first.
function step()
    local index = 1
    for at, packet in ipairs(queue) do
        if packet.next < packet.n then
            index = at
            break
        end
    end
    local packet = queue[index]
    if not packet then
        ticker:Cancel()
        ticker = nil
        return
    end
    local id = packet.next
    packet.next, packet.left = id + 1, packet.left - 1
    show(frame(packet, id, id < packet.n and packet.blocks[id + 1] or repair(packet)))
    if packet.left == 0 or packet.next > MAX_ID then
        table.remove(queue, index)
        packet.sentAt = GetTime()
        table.insert(waiting, packet)
        T.Fire("PacketSent", packet.seq)
    end
end

-- Blocks of 2-byte words: the stream, then zeros to fill the last block.
local function blocks(stream)
    local list = {}
    for start = 1, #stream, WORDS * 2 do
        local block = {}
        for word = 1, WORDS do
            local high, low = stream:byte(start + word * 2 - 2, start + word * 2 - 1)
            block[word] = (high or 0) * 256 + (low or 0)
        end
        table.insert(list, block)
    end
    return list
end

local function encode(packet)
    return C_EncodingUtil.CompressString(C_EncodingUtil.SerializeJSON(packet), Enum.CompressionMethod.Zlib)
end

local function base32(data)
    local out = {}
    for start = 1, #data, 5 do
        local a, b, c, d, e = data:byte(start, start + 4)
        local high, low = a * 65536 + b * 256 + c, d * 256 + e
        local digits = {
            math.floor(high / 524288), math.floor(high / 16384) % 32, math.floor(high / 512) % 32, math.floor(high / 16) % 32,
            high % 16 * 2 + math.floor(low / 32768), math.floor(low / 1024) % 32, math.floor(low / 32) % 32, low % 32,
        }
        for index, digit in ipairs(digits) do
            digits[index] = BASE32:sub(digit + 1, digit + 1)
        end
        out[#out + 1] = table.concat(digits)
    end
    return table.concat(out)
end

-- Writes a compressed stream to the client's log: lines under prefix, then padding to flush the block.
local syncSeq = 0

local function writeLog(prefix, id, rawStream)
    local write = C_Log and C_Log.LogMessage
    if not write then
        return false
    end
    local started = clock()
    local stream = rawStream .. string.rep("\0", -#rawStream % 5)
    local parts = math.ceil(#stream / LOG_BYTES)
    local ok = pcall(function()
        for part = 1, parts do
            local text = base32(stream:sub((part - 1) * LOG_BYTES + 1, part * LOG_BYTES))
            write(string.format("%s_%s_%d_%d_%d_%s", prefix, Transport.session:sub(2), id, part, parts, text))
        end
        for _ = 1, LOG_PADS do
            write(LOG_PAD)
        end
    end)
    logTime = clock() - started
    return ok
end

local function log(packet)
    return writeLog("TBC1", packet.seq, packet.stream)
end

-- Pushes a private character sync snapshot through the client's log without touching AddOns.txt frames.
function Transport.PushSync(snapshot)
    local ok, body = pcall(encode, snapshot)
    if not ok or #body > 65535 then
        return false
    end
    syncSeq = syncSeq + 1
    local stream = string.char(math.floor(#body / 256), #body % 256) .. body
    return writeLog("TBCS1", syncSeq, stream)
end

local function frames(packet)
    packet.blocks = packet.blocks or blocks(packet.stream)
    packet.n, packet.next, packet.x = #packet.blocks, packet.next or 0, packet.x or START
    packet.left, packet.logged = round(packet.n), nil
    send(packet)
end

function Transport.Send(packet)
    if not C_AddOns.DoesAddOnExist(bits[BITS]) then
        return nil, "uninstalled"
    end
    seq = seq + 1
    packet.seq, packet.session, packet.at = seq, Transport.session, time()
    packet.m = T.Sync.Measured and T.Sync.Measured(SLOTS - slot + 1, saves > 0 and saveTime / saves or 0, logTime)
    local ok, body = pcall(encode, packet)
    if not ok then
        return nil, "unencodable"
    elseif #body > 65535 then
        return nil, "oversized"
    end
    local sent = { seq = seq, tag = (tags + seq) % 256, stream = string.char(math.floor(#body / 256), #body % 256) .. body }
    if logLane ~= nil and log(sent) and logLane then
        -- PacketSent goes out after the caller has the seq.
        sent.logged, sent.sentAt = true, GetTime()
        table.insert(waiting, sent)
        C_Timer.After(0, function() T.Fire("PacketSent", sent.seq) end)
    else
        frames(sent)
    end
    return seq
end

-- "delivered", "failed", "sending" or "sent" (waiting for the app). A late ack still delivers a failed packet.
function Transport.Delivery(packetSeq)
    if settled[packetSeq] then
        return settled[packetSeq]
    end
    for _, packet in ipairs(queue) do
        if packet.seq == packetSeq then
            return "sending"
        end
    end
    return "sent"
end

-- Each payload settles the packets: acked ones are delivered; one the app is short of gets a top-up of repair frames;
-- one the app hasn't got by the ack window is not delivered. A packet that went to the client's log alone goes out
-- again in frames first, and so does every later packet of this UI session.
function Transport.Settle(acks, short, lane)
    for _, packetSeq in ipairs(acks) do
        settled[packetSeq] = "delivered"
    end
    if lane == "log" and logLane == false then
        logLane = true
    end
    local now = GetTime()
    for index = #waiting, 1, -1 do
        local packet, missing = waiting[index], nil
        for _, entry in ipairs(short or {}) do
            if entry[1] == packet.tag and entry[2] == packet.n then
                missing = entry[3]
            end
        end
        if settled[packet.seq] then
            table.remove(waiting, index)
        elseif packet.logged then
            if now - packet.sentAt >= ACK_WINDOW then
                table.remove(waiting, index)
                logLane = nil
                frames(packet)
            end
        elseif missing and packet.next <= MAX_ID then
            table.remove(waiting, index)
            packet.left = round(missing)
            send(packet)
        elseif missing or now - packet.sentAt >= ACK_WINDOW then
            table.remove(waiting, index)
            settled[packet.seq] = "failed"
        end
    end
end

function Transport.SlotsLeft()
    return SLOTS - slot + 1
end

function Transport.Load()
    if slot > SLOTS then
        return false, "exhausted"
    end
    local name = string.format("thott-bot-chat-slot-%03d", slot)
    if not C_AddOns.DoesAddOnExist(name) then
        return false, "uninstalled"
    end
    C_AddOns.EnableAddOn(name)
    local loaded, reason = C_AddOns.LoadAddOn(name)
    if not loaded then
        return false, reason
    end
    slot = slot + 1
    return true
end

function thott_bot_chat_receive(json)
    local ok, data = pcall(C_EncodingUtil.DeserializeJSON, json)
    if ok and type(data) == "table" and data.v == VERSION then
        T.Store.Apply(data)
    else
        T.Fire("Problem", "unreadable")
    end
end
