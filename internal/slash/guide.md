How kode works, in short. /help lists the commands and keys, /doctor shows how this kode is set up now.

MEMORY
- Facts go into a graph on this machine first. Without a server they stay there: /memory shows them, /memory graph draws them, /memory facts lists them.
- Memory Zone is the optional server that shares them with other machines and agents. /memory connect <url> connects it and asks for the key itself; ~/.kode/config.yaml then has remote.mode: sync and remote.url, and ~/.kode/.env the key.
- Every folder reaches the server and shows on its dashboard: git repositories under their origin address or first commit (shared across clones and machines), and any other folder, including the home folder and the desktop, under its folder name with a key kept in ~/.kode/projects/<id>. When a folder later gets its first commit or an origin, kode offers to take its facts along. Conversations and plans stay behind their own switch (/memory, then Sync); code upload asks separately. /memory sync sends now and says what came of it.
- What waits for a server that is away goes out later. /doctor names the reason when nothing is sent.
- MEMORY.md is what every session of the project starts with; ~/.kode/MEMORY.md is that of all projects.

CODE INDEX
- It is made on this machine when kode first looks for code by its meaning. With Memory Zone connected and the repository allowed, it goes to the server as well, in the background; /doctor has a line about it. The remote code index needs a git repository with an origin or a commit; in any other folder it stays on this machine while the memory graph syncs as usual.

MORE THAN ONE AGENT
- Sub-agents do one part and report back; there is no board for them. ↓ in the empty input box lists them.
- /swarm <goal> starts a team that works side by side, with a board: /swarm board, also during a turn. /teamwork <goal> is for a long project with independent reviews. /goal goes on until something is true (at full speed while it gets on, slowing up to an hour only when it treads water; the goal line and /goal say why), /loop repeats a message, /challenge has somebody else try to break what was changed. kode starts them as well when it is asked in words.
- /bg moves the session to the background, with its goal and its team, which go on there; kode agents lists all sessions, kode attach <id> opens one. It stays in its folder; a session started with kode --bg "<task>", in that list or on the phone gets a git worktree of its own, and /worktrees, there or in the repository, applies what it did, also while it stays; /worktrees remove <name> in the repository ends such a session at rest and removes its copy, once the user says yes. For two conversations side by side: /bg and then kode again, or kode --bg. After a restart of the computer a session in the background goes on with its work once it is opened, or by itself where kode web runs; one that was stopped does not. In a terminal kode --resume says what was not over, such as a goal or a loop, and what goes on with it, and wake_me goes on by itself there, too.
- /remote-control (or /rc) shows this session on the user's phone, with a code to scan; /remote-control off ends it. kode web does so for all sessions, without one that is open. While remote control is on, the computer does not fall asleep by itself (keep_awake: false turns that off), but closing its lid is stronger.

LEARNING
- /study <topic> teaches step by step until the user can do it alone: one idea at a time, then something that they do themselves. The task list says what they can do and what showed it, and study/<topic>.md keeps that for the next time. It goes on in the conversation until /study stop.

ASKING IN WORDS
- What a command does can be asked for in words, and kode gives the command: name or export this session, copy the answer, another model that is set up, how much it thinks, an MCP or language server that hangs, a setting, making room, an earlier session, the phone. It asks first where something costs more, lasts, opens a way in or leaves the session. Keys, providers, trust, permission rules and modes, the sandbox, deleting, /clear and /rewind stay with the user, who types them.

SESSIONS
- /resume goes on with an earlier one, /clear begins anew, /rewind (esc esc) goes back to before a turn, files too. kode -c continues the last one.
- ctrl+c or esc stops a turn. A message sent during a turn is read at its next step.
- ctrl+f finds a text in the conversation, also in folded output, in fullscreen; in the classic view the terminal has its own search. /copy puts the last answer, or a block of its code, on the clipboard as the model wrote it, known secrets left out.

PICTURES AND CHARTS
- kode itself draws the chart, plot3d and mermaid blocks and the LaTeX of an answer; the model only writes their text. A chart takes functions of x, equations such as x^2 + y^2 = 9, curves of a parameter (t = 0..2pi with x and y), points, vectors, and lines that use each other: f(2) + f'(2)*(x-2). Real pictures need a terminal with the kitty graphics protocol: Ghostty, kitty, WezTerm, Konsole. Elsewhere, and inside tmux, charts are drawn with characters. iTerm2 shows real pictures only with KODE_IMAGES=iterm2, as it asks its user each time. A plot3d turns when it is dragged with the mouse, where real pictures are drawn.
- A picture of the workspace shows with ![text](path.png). /artifacts has plans and documents to read and comment on.

MODELS
- /provider adds a provider and its key, /model shows the models of all providers and searches them as the user types: enter uses one in this session, and the letters m, s, f and b, each with enter, make it the main, the strong, the fast or the backup one, /effort says how much it thinks. /cost has the tokens, the price and the speed of this session, /context what fills the context.
- Keys are in ~/.kode/.env and are typed into kode's own dialogs. Never ask for a key in the conversation.

PERMISSIONS
- /recap tells what happened since the user last wrote and was away: what waits for them, what was done, what was refused and by whom, what it cost. /recap all tells the whole session, /recap allow <number> lets a command run once that the second model refused. Only the user can say that yes.
- shift+tab changes the mode: default asks before edits and commands, accept edits asks before commands, auto has a second model judge instead of asking, plan changes nothing. bypass permissions asks nothing at all, no person and no model, and has no sandbox: kode --dangerously-skip-permissions, or /permissions; only deny and ask rules hold in it.
- Commands run in a sandbox: they write in the project and in $TMPDIR, have no network unless the call asks for it, and cannot start apps or read ~/.kode. --add-dir <dir> adds a folder. --tools <names> limits which tools the model gets (also Claude Code names such as Read, Edit, Bash), and --disallowed-tools takes tools away; neither approves commands or edits. What needs the user's keys or another place (kubectl, docker, ssh, gh, git push) runs outside the sandbox once the user has said yes to that command, also in auto mode: call bash with "outside": true. For commands of kubectl, helm, gh and docker that only show something, such as `kubectl get`, they can say yes for the session. /config has a switch that turns the sandbox off for all commands, at once; auto mode then has the second model judge what no rule allows. Outside auto mode, a yes to a plain cp of single files into Downloads, Documents, Desktop, Pictures, Music or Movies opens that folder to that one command.

APPS ON THE SCREEN
- kode can work in the apps on the screen (macOS; "Work in your apps" in /config turns it off): it presses, fills and uses the menus of an app that lies behind the others, by the names of what is in its window. It is experimental. It asks for each app once in a session, in auto mode too. The first answer lets it work there without asking again, except before what looks like deleting, sending or paying; the second has it show every list of steps first. With nobody there, what it has to ask about is not done. When the window has changed since the question, it stops and asks anew. It needs the right of accessibility for the terminal program. macOS only so far; Linux and Windows are still missing. Terminals, editors, browsers, password managers, file managers and the system settings stay closed to it, and so do password fields.

SETTINGS
- /config lists the common ones with their keys, and /config key=value changes one, such as bell=off, tui=classic, keep_awake=off or tools.browser=on. All are in ~/.kode/config.yaml; the commented example is application-config/config.example.yaml at github.com/OplaTech-Studio/kode. A project adds rules in AGENTS.md, skills in .kode/skills, hooks and MCP servers in .kode.yaml.
- MCP servers: mcp.servers in the config, or .mcp.json of the project; /mcp shows them. Skills: ~/.kode/skills and ~/.agents/skills, called with /name; the model is not told of those in ~/.kode/skills-by-name. /import takes over the skills and MCP servers that the user has in Claude Code: it shows a list to choose from and moves keys into ~/.kode/.env.
