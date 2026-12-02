--!nonstrict
-- Arch Spoofer — Studio plugin  ·  credits: @archyyvv
-- Talks to the desktop app on http://127.0.0.1:{{PORT}} (localhost only).
-- Scans the open place for asset ids and applies old->new id replacements.
-- Instance coverage and replacement rules follow Asset-Reuploader's
-- AssetIdFilter (GetAssetIds / ChangeIds).

local HttpService = game:GetService("HttpService")
local ScriptEditorService = game:GetService("ScriptEditorService")
local ChangeHistoryService = game:GetService("ChangeHistoryService")
local RunService = game:GetService("RunService")

if RunService:IsRunning() then
	return -- never run inside play-test sessions
end

local VERSION = "{{VERSION}}"
local BASE = "http://127.0.0.1:{{PORT}}"

local toolbar = plugin:CreateToolbar("Arch Spoofer")
local button = toolbar:CreateButton("ArchReuploaderConnect", "Connect to Arch Spoofer", "", "Connect")
button.ClickableWhenViewportHidden = true

local connected = false
local idMap: { [number]: { Instance } } = {}

local function log(...)
	print("[Arch Spoofer]", ...)
end

local function request(method: string, path: string, body: any?): (boolean, any)
	local ok, res = pcall(function()
		return HttpService:RequestAsync({
			Url = BASE .. path,
			Method = method,
			Headers = { ["Content-Type"] = "application/json" },
			Body = body and HttpService:JSONEncode(body) or nil,
		})
	end)
	if not ok then
		return false, res
	end
	if not res.Success then
		return false, ("HTTP %d"):format(res.StatusCode)
	end
	if res.Body == "" then
		return true, nil
	end
	local decoded, data = pcall(HttpService.JSONDecode, HttpService, res.Body)
	return decoded, data
end

-------------------------------------------------------------------- ids

local function isValidId(n: number?): boolean
	if not n or n <= 0 or n % 1 ~= 0 then
		return false
	end
	local len = #string.format("%d", n)
	return len >= 7 and len <= 15
end

-- Longest valid digit run (same as the original's pickBestValidAssetId).
local function bestId(s: string): number?
	local best, bestLen = nil, 0
	for m in string.gmatch(s, "%d+") do
		local n = tonumber(m)
		if isValidId(n) and (#m > bestLen or (#m == bestLen and best and n > best)) then
			best, bestLen = n, #m
		end
	end
	return best
end

local strictPatterns = {
	"rbxassetid://(%d+)",
	"[%?&][iI][dD]=(%d+)",
	"/asset/(%d+)",
	"/library/(%d+)",
	"/store/asset/(%d+)",
	"AnimationId%s*=%s*[\"']?(%d+)",
	"[Aa]sset[Ii]d%s*[=:]%s*(%d+)",
}

local function textIds(s: string, aggressive: boolean): { number }
	local seen, out = {}, {}
	local function add(m)
		local n = tonumber(m)
		if isValidId(n) and not seen[n] then
			seen[n] = true
			table.insert(out, n)
		end
	end
	if aggressive then
		for m in string.gmatch(s, "%d+") do
			add(m)
		end
	else
		for _, p in strictPatterns do
			for m in string.gmatch(s, p) do
				add(m)
			end
		end
	end
	return out
end

-- Whole-number replace (Lua frontier pattern, like the original).
local function replaceToken(s: string, old: number, new: number): (string, number)
	return string.gsub(s, "%f[%d]" .. string.format("%d", old) .. "%f[%D]", string.format("%d", new))
end

-------------------------------------------------------------------- scan

local function holderFor(inst: Instance, opts): (string?, string?, string?)
	local c = inst.ClassName
	if c == "Animation" and opts.animations then
		return "Animation", "AnimationId", "Animation"
	elseif c == "Sound" and opts.sounds then
		return "Sound", "SoundId", "Audio"
	elseif inst:IsA("LuaSourceContainer") and opts.scripts and (c == "Script" or c == "LocalScript" or c == "ModuleScript") then
		return "Script", "Source", nil
	elseif c == "StringValue" and opts.stringValues then
		return "StringValue", "Value", nil
	elseif (c == "NumberValue" or c == "IntValue") and opts.numberValues then
		return "NumberValue", "Value", nil
	end
	return nil
end

local function scan(opts)
	idMap = {}
	local refs = {}
	for _, inst in game:GetDescendants() do
		local ok, holder, prop, expect = pcall(holderFor, inst, opts)
		if not ok or not holder then
			continue
		end
		local found = {}
		local okRead, value = pcall(function()
			return (inst :: any)[prop]
		end)
		if not okRead then
			continue
		end
		if holder == "Animation" or holder == "Sound" then
			local id = bestId(tostring(value))
			if id then
				found = { id }
			end
		elseif holder == "NumberValue" then
			if isValidId(tonumber(value)) then
				found = { tonumber(value) }
			end
		else
			found = textIds(tostring(value), opts.aggressive)
		end
		for _, id in found do
			idMap[id] = idMap[id] or {}
			table.insert(idMap[id], inst)
			table.insert(refs, {
				id = string.format("%d", id), -- string: keeps 15-digit ids exact in JSON
				holder = holder,
				class = inst.ClassName,
				prop = prop,
				path = inst:GetFullName(),
				expect = expect,
			})
		end
	end
	return refs
end

local function sendScan(opts)
	local refs = scan(opts)
	log(("Scan: %d references found"):format(#refs))
	local CHUNK = 1500
	local total = math.max(1, math.ceil(#refs / CHUNK))
	for i = 1, total do
		local part = {}
		for k = (i - 1) * CHUNK + 1, math.min(i * CHUNK, #refs) do
			table.insert(part, refs[k])
		end
		local ok, err = request("POST", "/plugin/scan", {
			refs = part,
			reset = i == 1,
			final = i == total,
			placeName = game.Name,
			placeId = game.PlaceId,
		})
		if not ok then
			warn("[Arch Spoofer] Could not send scan:", err)
			return
		end
	end
end

-------------------------------------------------------------------- apply

local function setScript(inst: LuaSourceContainer, pairs_)
	local source = (inst :: any).Source
	local changed = 0
	for _, p in pairs_ do
		local n
		source, n = replaceToken(source, p.oldId, p.newId)
		changed += n
	end
	if changed == 0 then
		return 0
	end
	local ok = pcall(function()
		ScriptEditorService:UpdateSourceAsync(inst, function()
			return source
		end)
	end)
	if not ok then
		(inst :: any).Source = source
	end
	return changed
end

local function setProperty(inst: Instance, prop: string, old: number, new: number): number
	local current = (inst :: any)[prop]
	if typeof(current) == "number" then
		if current == old then
			(inst :: any)[prop] = new
			return 1
		end
		return 0
	end
	local s, n = replaceToken(tostring(current), old, new)
	if n > 0 then
		(inst :: any)[prop] = s
	end
	return n
end

local propOf = {
	Animation = "AnimationId",
	Sound = "SoundId",
	StringValue = "Value",
	NumberValue = "Value",
	IntValue = "Value",
}

local function apply(mappings, opts)
	if #mappings == 0 then
		return
	end
	-- Rescan if we have no instance map (e.g. plugin reloaded).
	if next(idMap) == nil then
		scan(opts)
	end
	local recording = ChangeHistoryService:TryBeginRecording("Arch Spoofer: replace ids")
	local replaced, failed, errors = 0, 0, {}
	local scripts = {}
	for _, p in mappings do
		for _, inst in idMap[p.oldId] or {} do
			if inst.Parent == nil and inst ~= game then
				continue
			end
			if inst:IsA("LuaSourceContainer") then
				scripts[inst] = scripts[inst] or {}
				table.insert(scripts[inst], p)
			else
				local prop = propOf[inst.ClassName]
				if prop then
					local ok, res = pcall(setProperty, inst, prop, p.oldId, p.newId)
					if ok then
						replaced += res
					else
						failed += 1
						table.insert(errors, inst:GetFullName() .. ": " .. tostring(res))
					end
				end
			end
		end
		-- keep the map consistent for later batches
		idMap[p.newId] = idMap[p.oldId]
		idMap[p.oldId] = nil
	end
	for inst, list in scripts do
		local ok, res = pcall(setScript, inst, list)
		if ok then
			replaced += res
		else
			failed += 1
			table.insert(errors, inst:GetFullName() .. ": " .. tostring(res))
		end
	end
	if recording then
		ChangeHistoryService:FinishRecording(recording, Enum.FinishRecordingOperation.Commit)
	end
	log(("Replaced %d references (%d errors)"):format(replaced, failed))
	request("POST", "/plugin/applied", { replaced = replaced, failed = failed, errors = errors })
end

-------------------------------------------------------------------- loop

local function hello(): boolean
	local ok, res = request("POST", "/plugin/hello", {
		version = VERSION,
		placeId = game.PlaceId,
		placeName = game.Name,
		creatorId = game.CreatorId,
		creatorType = game.CreatorType.Name,
	})
	return ok and res and res.ok
end

local function loop()
	local failures = 0
	while connected do
		local ok, res = request("GET", "/plugin/poll")
		if ok and res then
			failures = 0
			local opts = res.options or {}
			if res.command == "scan" then
				sendScan(opts)
			end
			if res.mappings and #res.mappings > 0 then
				apply(res.mappings, opts)
			end
		else
			failures += 1
			if failures >= 5 then
				warn("[Arch Spoofer] Lost connection to the app.")
				connected = false
				button:SetActive(false)
				break
			end
		end
		task.wait(1)
	end
end

button.Click:Connect(function()
	if connected then
		connected = false
		button:SetActive(false)
		log("Disconnected")
		return
	end
	if not hello() then
		warn("[Arch Spoofer] App not found at " .. BASE .. ". Is it open? (Allow the plugin HTTP requests if Studio asks)")
		button:SetActive(false)
		return
	end
	connected = true
	button:SetActive(true)
	log("Connected to " .. BASE)
	task.spawn(loop)
end)

-- Auto-connect silently if the app is already running.
task.defer(function()
	if not connected and hello() then
		connected = true
		button:SetActive(true)
		log("Connected to " .. BASE)
		loop()
	end
end)
