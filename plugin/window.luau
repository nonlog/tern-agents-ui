-- Palette commands for native Tern TSP chats (tclaude / tcodex / tpi) on Windows.

local function open(cx, command: string, extra: string, in_tab: boolean)
	local id = cx.session:focused()
	local pane = if id then cx.session:pane(id) else nil
	local cwd = if pane and pane.cwd ~= "" then pane.cwd else nil
	local launch = { command = command .. extra, cwd = cwd }
	if in_tab or not id then
		cx.layout:new_tab(launch)
	else
		cx.layout:split(id, "right", launch)
	end
end

local agents = {
	{ id = "pi", name = "Pi", command = "tpi", icon = "pi-mark" },
	{ id = "claude", name = "Claude", command = "tclaude", icon = "app-claude" },
	{ id = "codex", name = "Codex", command = "tcodex", icon = "app-codex" },
	{ id = "droid", name = "Droid", command = "tdroid", icon = "droid-mark" },
}

for _, agent in ipairs(agents) do
	tern.command({
		id = agent.id .. "-chat",
		title = "New " .. agent.name .. " chat",
		icon = agent.icon,
		run = function(cx)
			open(cx, agent.command, "", true)
		end,
	})
	tern.command({
		id = agent.id .. "-chat-split",
		title = "New " .. agent.name .. " chat (Split)",
		icon = agent.icon,
		run = function(cx)
			open(cx, agent.command, "", false)
		end,
	})
	tern.command({
		id = agent.id .. "-continue",
		title = "Continue last " .. agent.name .. " chat",
		icon = agent.icon,
		run = function(cx)
			open(cx, agent.command, " -continue", true)
		end,
	})
end
