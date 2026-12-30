# LBSG Proxy (Minecraft Bedrock, Go)

Middleman proxy with Xbox login, custom aqua commands, auto-miner and auto-disconnect.

## Quick start (easiest)
Install Node.js 18+ (https://nodejs.org), then in this folder:

    node index.js            # installs everything and starts the proxy
    node index.js lifeboat   # same, with a profile (own / lifeboat)
    node index.js add        # add your Xbox account
    node index.js --setup    # only install, don't start

`index.js` finds Go (or downloads it into `./.go-runtime`, nothing is installed system-wide), downloads all Go modules, then starts the proxy. Everything below is the manual way.

## Requirements
- Go 1.24+ (https://go.dev/dl/)
- A Microsoft/Xbox account that owns Minecraft Bedrock

## Setup
1. `go mod tidy`
2. Open `config.json` and replace `YOUR_IP:19132` in the `own` profile with your server's IP:port.
3. `go run . add`   (Xbox login, one time, token saved to Auth/token.json)

## Run
- Lifeboat:        `go run . lifeboat`
- Your own server: `go run . own`
- (`go run .` uses the "active" profile from config.json)

In Minecraft add a server: address = this PC's IP, port 19132.

The server's resource packs (NPC models) are fetched fresh from the server every time a player joins the proxy (no restart needed); if the server can't be reached, the packs of the last successful fetch are used.

## Commands
Proxy messages are italic: **green** = on / done, **red** = off / error, **yellow** = information.
- `/.fullbright`   toggle night vision
- `/.reverse on` / `off`  packet recorder for reverse engineering: while ON, running a command that starts with `/?` saves every packet (both directions) sent after it to `Captures/reverse_<time>_<command>.log`. Also: `/.reverse window <s>` (default 10, 0 = until the next `/?` command), `bytes <n>` (payload bytes per packet, default 2048, 0 = all), `filter on|off` (hide movement / chunk / time spam), `status`.
- `/.nick`         opens a form (`/.nick reset` clears)
- `/.joinalerts`   toggle `[+] Name joined` (green) / `[-] Name left 1h10m 1s` (red) chat messages, only you see them (`on` / `off` also work). Shop / teleport NPCs and holograms in the player list are ignored.

### Mining: `/.mine`
- `/.mine on` / `/.mine off`  start / stop the grade miner
- `/.mine grade <A-Z>`  your mine (needs its coordinates, see `mines.json`)
- `/.mine 360 [A-Z]`  mines every block within 5 blocks around you (all directions, never the block under your feet) **but only inside the area of your mine**: the corners and ladder you set with `/.grade` (or `mines.json`), from the top layer to the bottom layer; the ladder column is never touched. It uses the grade you picked with `/.mine grade`, or the letter you give. When nothing is in reach it walks to the nearest blocks inside the area (tunnelling its own stairs out of pits, never through the walls), mines again, and repeats forever. Started outside the area it climbs down the ladder first, and if the mine is reset and you land at the entrance again it walks back in by itself. Stop with `/.mine off`. AutoSell works in it, AutoRepair does not.
- `/.mine book <1-9|auto>`, `/.mine pickaxe <1-9|auto>`  pin the hotbar slot of the menu book / pickaxe if the proxy does not find it by itself (`auto` = find it again).
- Mine reset: when the server resets the mine (the top layer is full of blocks again and/or you are teleported back to the entrance) the miner starts again from the first layer: pickaxe check, world check, down the ladder, layer 1.
- It checks itself every second: the pickaxe must be in the hotbar and in your hand (it takes it again if something switched it away), and the blocks around you must be loaded (if the world data never arrives it stops with a message instead of doing nothing). A block that failed is tried again after 45 seconds, and a block type is only written off after 12 failures in a row (never right after a teleport).
- The book is looked for during 5 seconds (the inventory may still be arriving). If it is in your main inventory instead of the hotbar you are told so.
- Mine reset: if you end up outside the mine for 2 seconds while mining (the reset teleports you out, to the entrance next to the mine), or the top layer is full again, the miner starts again from layer 1: the blocks it had mined are put back into its picture of the world, it checks pickaxe and world, climbs down the ladder and **steps off the ladder** next to the blocks. It never mines standing on the ladder.
- Unbreakable blocks (the bedrock floor of a mine): when the server answers a break with "break time: never" twice, that block type is skipped for the rest of the session, in the grade miner, `/.mine 360` and Baritone. The type is also skipped for good after 12 failed breaks in a row (the counters are no longer reset by the 45 second retry of single blocks).
- `/.mine skip`  skips the 3 second "are you mining right now" check at the mine (it is kept by default, silently: if you mine a block yourself during those 3 seconds the auto-miner does not take over)
- `/.mine autosell on|off`, `/.mine autosell command` (sends `/sell`), `/.mine autosell menu` (holds the menu book, right-clicks it, presses **Sell All Blocks**, goes back to the pickaxe; mining continues), `/.mine autosell inventory <1-34>` (slots used that trigger a sale, default 18). After a sale: `Sold 128 Stone blocks and 64 Coal Ore blocks`.
- `/.mine autorepair on|off`, `/.mine autorepair durability <10-50>` (default 20%): stops, `/spawn`, walks to the Repair Man, clicks him, answers *Yes*, goes back.
- Getting into the mine: it climbs all the way down the ladder, steps off onto the blocks of the layer it is going to mine, and only then starts mining. To get there it no longer walks to "Go To Your Mine": it opens the menu book and presses **Teleport to Mine <your grade>**, waits (silently) until you are there, then the 3 second check, then it scans the mine and mines it layer by layer. Needs the menu book (any book) and a pickaxe in the hotbar.

### Combat
- `/.autoswitch on|off`, `slot <1-9>` (run it once per slot: `slot 1`, `slot 2`; run a slot again to remove it, `slot clear`), `delay <0-5>` (ms between your hit and the switch), `chance <1-100>`: every time you hit, your hotbar switches to the next chosen slot (1 -> 2 -> 1 -> ...), so each hit is made with the other item. The switch is real (your hotbar moves too). If you hold a slot that is not in the list, the first slot of the list is used.
- `/.velocity on|off`, `horizontal <0-100>`, `vertical <0-100>`, `chance <1-100>`: take less knockback (0 = none, 100 = full).
- `/.autojumpreset on|off`, `chance <1-100>`: when you are hit on the ground you jump at that moment (a real jump: your game gets the jump speed and the sprint-jump boost, the server gets the jump keys).
- `/.reach on|off`, `range <3-10>`: when you swing and your game did not attack, the proxy attacks the nearest player you are aiming at within the range (nothing solid in between).
- `/.friend on|off|list`: with it on, middle-click a player to add / remove a friend (saved in `friends.json`). AutoSwitch, Reach, AutoCrit and Tracers ignore friends.
- `/.autocrit`, `/.forcecrit` as before.

### Mod alerts (Discord)
- `/.webhookalerts webhookurl <discord webhook url>` saves your webhook (in `webhook.json`, keep it private); `/.webhookalerts test` sends a test message, `/.webhookalerts clear` removes it.
- `/.joinalerts modjoins [on|off]`: when a moderator from `mods.txt` is on the server - joins, or is already online when you turn it on or connect - the proxy sends a **red embed** `Mod <name> was spotted in your server at <time>.` with an **@everyone** ping to the webhook, and tells you in chat. A mod that leaves and comes back is reported again.
- `mods.txt` is created next to the proxy on first use with the default list; edit it to add or remove names (one in-game name per line, `#` = comment). Names are compared without colour codes and ignoring upper/lower case.

### Configs
- `/.config save <name>`, `/.config load <name>`, `/.config remove <name>`, `/.config list`: saves all module settings (what is on and every value: AutoSwitch slots / delay / chance, Velocity %, AutoJumpReset, Reach range, Friend, AutoCrit, Tracers, Timer, Disconnect, Ping, JoinAlerts, ModJoins, Arraylist, and the `/.mine` settings: grade, skip, autosell, autorepair, book / pickaxe slots). 2 configs at most (saving under an existing name overwrites it). Loading replays everything quietly and prints one line. Stored in `configs.json`. The miner itself (`/.mine on`) is not started by a load, and the Disabler is not saved.

### FOV mining, autosprint, Target Info
- `/.mine fov <30-120>` (default 60): the miner (`/.mine on` and `/.mine 360`) only aims at and breaks blocks inside a cone of that many degrees around a heading. When no block in the cone can be hit, the heading turns to the nearest block that can, and it works through the blocks in that new view. It first mines the block under your feet (you drop into the layer), then the blocks near you. In `/.mine 360` this happens once at every new spot.
- AutoSell and AutoRepair now also work in `/.mine 360` (after a repair it teleports back with the book and carries on in 360 mode).
- `/.autosprint on|off`: the server is told you sprint while you walk forward (not while sneaking). Only the input the server sees changes; your own game keeps its walking animation.
- `/.userspec`: lists the players on the server. `/.userspec <ign>` picks one (a unique start of the name is enough); `/.userspec reach` shows how far that player hits (green up to 3 blocks, red above), `/.userspec speed` shows their speed in blocks per second (green up to 8, red above); add `off` to hide a row. `/.userspec off` removes the panel, `/.userspec pad <0-40>` moves it up or down. The "Target Info" panel is drawn at the bottom right: it is part of the HUD text, pushed down by blank lines, so adjust `pad` to your screen size / GUI scale. Reach is measured when the player swings and a player takes a hit within 0.45 s (distance from their eye to the other player's body); it shows `-` until the first hit and again after 8 s without one.

### Ping
- `/.ping on|off`: a live `Ping 45ms` row in the arraylist (updated every second; green up to 80 ms, yellow up to 150 ms, red above). It is the ping between the proxy and the server (round trip), not between you and the proxy.

### Arraylist
- `/.arraylist on|off`: OFF hides everything - the "Ace Proxy" title, the module list, the pop-ups and every proxy chat message - while the modules keep working.
- The list shows the title (aqua gradient) and one row per module that is ON: dark grey name, light grey values, e.g. `AutoJumpReset 100%`, `Velocity H 98% V 98%`, `AutoSwitch 1-2 1ms 100%`.

- `/.disabler`  the anticheat disabler is OFF by default `/.disabler` turns it on, a second `/.disabler` + confirm turns it off.
- `/.timer [1.1-3 | off]`  speeds up mining: while a miner is running the proxy sends the server extra input ticks and holds each block for less time (`/.timer 1.5`, `/.timer off`). It only helps if the server counts the player's input ticks; if blocks get refused the miner raises its hold time again by itself.
- `/.baritonemine block <name>`  scans the loaded chunks for that block (`diamond_ore`, `gold_ore`, ... also `diamond_ore,gold_ore`), walks / tunnels to the nearest vein, mines the **whole vein**, picks up the items it dropped, then moves on to the next vein until none are left in the loaded chunks
  - `/.baritonemine stop`, `/.baritonemine status`
  - Mines continuously (it doesn't wait for the server between blocks), digs straight down through the block under its feet when the ore is below, and picks up what the vein dropped (right after each block, and again at the end of the vein).
  - Keeps `/.baritonemine clearance <0-20>` blocks (default 10) away from gravel and from every block type on the avoid list. Gravel is detected automatically; for lava look at it and run `/.baritonemine avoid` (once per kind: source and flowing).
  - Needs a pickaxe in the hotbar. When the hunger bar drops to 14 or less (`/.baritonemine hunger <1-19>` changes it) it switches to the best food in the hotbar, eats, switches back to the pickaxe and carries on. No food in the hotbar = it stops.
  - Block names are read from the server's creative inventory (so they match this server's block ids). `diamond_ore` also covers `deepslate_diamond_ore`. If a name is unknown, look at one and run the command again.
  - Lava / water are not recognised by themselves: look at them and run `/.baritonemine avoid` (`avoid reset` clears). Block types the server refuses to break twice are avoided automatically.
- `/.autocrit`     every hit while above the ground - even by a pixel - is a critical hit (100%, no throttle)
- `/.forcecrit`    EVERY hit is a critical hit, also while standing on the ground (lifts you a few hundredths of a block and leaves you falling right before each attack)
- `/.npcs`         lists the entities the proxy received (NPC debug)
- `/.disconnect <hp>` auto-leave when your health reaches that value or lower
  - `/.disconnect 6`     disconnect at ≤ 6 HP
  - `/.disconnect off`   disable
  - `/.disconnect status`
## Notifications
Typing a command in chat shows its argument layouts in the game's auto-complete (like vanilla commands).
popup. Bedrock has no real bottom-right API, so it is drawn on the action bar and
shifted right with spaces. Tune `NotifyPad` / `NotifyDuration` in `Modules/registry.go`.

"Welcome" title "ACE Loaded" shows on join.

## Layout
- main.go    proxy core
- Config/    config.json loading (profiles)
- Auth/      Xbox login + token.json
- Modules/   commands + hooks (registry, nick, fullbright, world, mine, disconnect, autoswitch, velocity, reach, friend ...)

## Adding more grades (mines.json)
Put a `mines.json` next to `config.json` (re-read on every `/.mine grade`):

    {
      "B": {"x1": 0, "x2": 24, "z1": 0, "z2": 24, "topY": 14, "bottomY": 1, "ladderX": 12.5, "ladderZ": 24.7}
    }

x/z are two opposite corners; topY/bottomY the heights you read at the top and bottom of the mine; ladderX/Z the ladder column.

## NPCs
On start the proxy logs in once, downloads the server's resource packs and serves them to your game (NPC models live in them). Run `go run . add` first, restart after adding an account. If NPCs are still missing, run `/.npcs` in game: it shows whether the server sent them at all.

## HUD
The "Ace Proxy" title (aqua gradient) and the list of modules that are ON are drawn in the top-right corner by the HUD resource pack (`./HUDPack`, written on first start; `HUDPack/ui/hud_screen.json` has the position). Toggling a module also shows a short `Module » ON/OFF` pop-up. `/.arraylist off` hides all of it.

## LinePack

`/.tracers` draws its line with the `ace:tracer_line` particle from the `LinePack` resource pack (created in `./LinePack` on first start, served to your game with the HUD pack). The line is aqua; to change the colour or thickness edit `LinePack/particles/tracer_line.json` (`color` / `size`) and reconnect. Delete the folder to reset it.

## /.nick custom nametag
The `/.nick` form has a "Custom nametag" box: type the name you want shown for the chosen user (use `&` for colours, e.g. `&bCool`; empty = real name). Only you see it.

## /.nick grade
The `/.nick` form also has a "Grade" box: whatever you type replaces the letter in the grade badge, shown with dark grey brackets (`§8`; change `bracketColour` in nick.go to `§0` for pure black) around an aqua grade (e.g. `A` -> `§8[§bA§8]`). Use `&` for colours, e.g. `&cZ`; empty = no grade badge. Max 16 characters, brackets you type are removed. Only you see it.

## Website: accounts + Verify ID (Web/)
The proxy now hosts the Ace website itself (`Web/ace.html`). Open `http://YOUR_IP:8080` (port set in `config.json` -> `web.listen`; open that TCP port in your firewall).

**How it works**
1. Sign in to the site, press **+ Add an account** and sign in on Microsoft's own page with the code shown (3 minute timer; it stops by itself when you finish). Up to 10 accounts; click one to select it.
2. Join the proxy IP in Minecraft. If you are not verified yet you are kicked with a 6-character code ("You are not verified. Your code is ...").
3. Enter the code on the site's **Verify ID** page and press **Verify**, then join again. From now on joining the proxy connects you to the server as the account you selected on the site.

Notes
- The code is tied to your own Xbox ID, so nobody else can verify for you. It is valid for 10 minutes; joining again shows the same code until it expires.
- Everything is stored in `Auth/ace.json` (it contains Microsoft login tokens: keep it private, never share it).
- `go run . webuser add <name> <password>` adds a website login to `config.json` (and removes the built-in demo login). Restart the proxy afterwards.
- `config.json` -> `web`: `listen`, `proxyIp` (address shown on the site; empty = the address the site was opened on), `siteUrl` (what the kick message tells players to open, e.g. `https://ace.example.com`), `tlsCert`/`tlsKey` (serve https), `trustProxy` (only behind your own reverse proxy), `enabled: false` = the old single-account mode (`Auth/token.json`).
- The site is plain http unless you set `tlsCert`/`tlsKey` or put it behind an https reverse proxy. Do that before sharing it: the sign-in password travels over it.

## Hosting on your own PC so everyone can join (start.bat)
Double-click **`start.bat`** (Windows). It asks for administrator rights once, builds the proxy and runs the proxy + the website together. If the proxy stops it restarts by itself.

On start the proxy:
1. finds your public IP (asks api.ipify.org; set `web.proxyIp` in `config.json` to skip this, e.g. a domain name),
2. opens **UDP 19132** (Minecraft) and the website port (**TCP 8080**) in Windows Firewall,
3. asks your router to forward both ports to this PC (UPnP) - no router login needed,
4. prints the addresses to share, e.g. `Minecraft: 203.0.113.7 port 19132` and `Website: http://203.0.113.7:8080`.

If a step fails it says why. The usual causes:
- **UPnP is off in the router:** forward UDP 19132 and TCP 8080 to this PC by hand (router page, "Port forwarding"; the console prints this PC's address).
- **CGNAT** (your internet provider shares one public address between customers; mobile/5G and some fibre/cable plans): ports can not be forwarded at all. Use a tunnel such as playit.gg or ask the provider for a public IP. The console warns you when it detects this.
- Test from **mobile data** (not your Wi-Fi) to know if friends can really get in.
- Your public IP can change when the router restarts: restart `start.bat` (or use a domain name in `proxyIp`).

`config.json` -> `network`: `{"upnp": true, "firewall": true}` (both default to on; set to `false` to skip that step).
