package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol/login"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"github.com/sandertv/gophertunnel/minecraft/resource"
	"golang.org/x/oauth2"

	account "lbsg-proxy/Auth"
	config "lbsg-proxy/Config"
	modules "lbsg-proxy/Modules"
	nat "lbsg-proxy/Net"
	web "lbsg-proxy/Web"
)

const listenAddr = "0.0.0.0:19132"

// How long the proxy waits when connecting to the real server (resource pack
// fetch and the player's own login). "context deadline exceeded" means this ran
// out. Raise it if your connection to the server is slow.
const dialTimeout = 90 * time.Second

// site is the Ace website (accounts + Verify ID). nil = old single-account mode.
var (
	site     *web.Server
	siteAddr string // what the in-game kick message tells players to open
	publicIP string // the address friends use (found automatically, or web.proxyIp)
)

func main() {
	args := os.Args[1:]

	// `go run . add` -> add an Xbox account and exit.
	if len(args) > 0 && strings.EqualFold(args[0], "add") {
		addAccount()
		return
	}

	cfg, err := config.Load()
	if err != nil {
		log.Fatal(err)
	}
	// `go run . webuser add <name> <password>` -> add a login for the website.
	if len(args) > 0 && strings.EqualFold(args[0], "webuser") {
		webUser(cfg, args[1:])
		return
	}
	name := cfg.Active
	if len(args) > 0 {
		name = args[0] // `go run . own` / `go run . lifeboat`
	}
	profName, prof, err := cfg.Pick(name)
	if err != nil {
		log.Fatal(err)
	}

	// NPC fix: custom NPC models / entity definitions live in the server's
	// resource packs. A bare proxy sends none of them to your game, so the
	// NPCs stay invisible. The server's packs are fetched fresh EVERY time a
	// player joins (FetchResourcePacks below); our own packs (HUD, line) are
	// added on top of them.
	var ours []*resource.Pack
	if hud := loadHUDPack(); hud != nil {
		ours = append(ours, hud)
	}
	if line := loadLinePack(); line != nil {
		ours = append(ours, line)
	}
	fetcher := &packFetcher{addr: prof.Address, ours: ours}

	// shows why a game fails to log in (otherwise those failures are silent)
	log.Println("build: transfer-aware relay v2 (if you do not see this line, main.go was not replaced)")
	dbg := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug}))
	lcfg := minecraft.ListenConfig{
		StatusProvider:       minecraft.NewStatusProvider("LBSG Proxy", "Middleman"),
		ResourcePacks:        ours,
		TexturePacksRequired: true,
		FetchResourcePacks:   fetcher.fetch,
		// the library waits 200 ms between pack chunks by default, which makes big
		// packs take minutes. 50 ms is 4x faster; raise it again if a game fails
		// to download the packs.
		ResourcePackDelivery: minecraft.ResourcePackDeliveryConfig{ChunkSendDelay: 50 * time.Millisecond},
		ErrorLog:             dbg,
	}
	listener, err := lcfg.Listen("raknet", listenAddr)
	if err != nil {
		log.Fatal(err)
	}
	defer listener.Close()

	// Minecraft 1.26.60 and newer join servers over NetherNet (an HTTP request
	// on TCP 19132, then WebRTC over UDP) and no longer use RakNet. A proxy
	// that only listens for RakNet shows them "Terracotta" and logs nothing.
	// So listen for NetherNet too, on the same port number (TCP).
	nn, nnErr := lcfg.ListenNetwork(minecraft.NetherNet{Log: dbg}, listenAddr)
	if nnErr != nil {
		log.Printf("[net] NetherNet listener could not start (1.26.60+ games cannot join): %v", nnErr)
	} else {
		defer nn.Close()
		log.Printf("[net] NetherNet (Minecraft 1.26.60+) listening on TCP %s", listenAddr)
		go func() {
			for {
				c, err := nn.Accept()
				if err != nil {
					log.Println("[net] NetherNet accept stopped:", err)
					return
				}
				go handle(nn, c.(*minecraft.Conn), prof)
			}
		}()
	}

	log.Printf("Profile %q: listening on %s -> %s (own server: %v)", profName, listenAddr, prof.Address, prof.Own)
	go startupPing(prof.Address)
	go authCheck()
	if cfg.Web.On() {
		startSite(cfg)
	} else if !account.HasAccount() {
		log.Println("No account added yet. Type `add` here (or run `go run . add`).")
	}
	go publishPorts(cfg)

	go console()

	for {
		c, err := listener.Accept()
		if err != nil {
			log.Println("accept:", err)
			continue
		}
		go handle(listener, c.(*minecraft.Conn), prof)
	}
}

// startSite starts the Ace website.
func startSite(cfg *config.Config) {
	w := cfg.Web
	if w.ProxyIP == "" { // find the address friends have to use
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		if ip, err := nat.PublicIP(ctx); err == nil {
			w.ProxyIP = ip
		} else {
			log.Println("[net] could not find your public IP address:", err)
		}
		cancel()
	}
	publicIP = w.ProxyIP
	var err error
	site, err = web.New(web.Options{
		Listen:     w.Listen,
		ProxyIP:    w.ProxyIP,
		SiteURL:    w.SiteURL,
		TLSCert:    w.TLSCert,
		TLSKey:     w.TLSKey,
		StorePath:  filepath.Join("Auth", "ace.json"),
		Logins:     w.Logins,
		TrustProxy: w.TrustProxy,
		Start:      account.DeviceLogin,
	})
	if err != nil {
		log.Fatal("website: ", err)
	}
	siteAddr = w.SiteAddress()
	go func() {
		if err := site.ListenAndServe(); err != nil {
			log.Fatal("website: ", err)
		}
	}()
	log.Printf("Website: %s (listening on %s). Players must verify there before they can join.", siteAddr, w.Listen)
	for _, l := range w.Logins {
		if strings.EqualFold(l, config.DemoLogin) {
			log.Println("[web] WARNING: the built-in demo login is still enabled. Add your own: go run . webuser add <name> <password>")
		}
	}
	if w.TLSCert == "" && !w.TrustProxy {
		log.Println("[web] note: the site is plain http. Put it behind https (tlsCert/tlsKey in config.json, or a reverse proxy) before you share it.")
	}
}

// publishPorts makes the proxy and the website reachable from outside your
// Wi-Fi: Windows Firewall rules + router port forwarding (UPnP), then prints
// the addresses to share.
func publishPorts(cfg *config.Config) {
	maps := []nat.Mapping{{Proto: "UDP", Port: 19132, Desc: "Ace Proxy (Minecraft)"}}
	webPort := 0
	if cfg.Web.On() {
		if _, p, err := net.SplitHostPort(cfg.Web.Listen); err == nil {
			webPort, _ = strconv.Atoi(p)
		}
		if webPort > 0 {
			maps = append(maps, nat.Mapping{Proto: "TCP", Port: webPort, Desc: "Ace Website"})
		}
	}

	var notes []string
	if cfg.Network.FirewallOn() {
		if ok, err := nat.OpenFirewall(maps); err != nil {
			notes = append(notes, "Windows Firewall: could not open the ports ("+err.Error()+"). Start with start.bat and accept the administrator prompt.")
		} else if ok {
			log.Println("[net] Windows Firewall: ports opened")
		}
	}

	var rep nat.Report
	tryUPnP := cfg.Network.UpnpOn()
	if tryUPnP {
		rep = nat.OpenPorts(context.Background(), maps)
	}
	ip := publicIP
	if ip == "" {
		ip = rep.ExternalIP
	}
	local := rep.Local
	if local == "" {
		local = nat.LocalIP()
	}

	lines := []string{""}
	lines = append(lines, "==================== SHARE THESE ====================")
	if ip != "" {
		lines = append(lines, "  Minecraft (add server):  "+ip+"   port 19132")
		if webPort > 0 {
			lines = append(lines, "  Website:                 http://"+ip+":"+strconv.Itoa(webPort))
		}
	}
	if local != "" {
		lines = append(lines, "  Same Wi-Fi as you:       "+local+"   port 19132")
	}
	lines = append(lines, "=====================================================")

	switch {
	case !tryUPnP:
	case rep.Err != nil:
		notes = append(notes, "Router: automatic port forwarding did not work ("+rep.Err.Error()+").")
	case len(rep.Failed) > 0:
		for k, err := range rep.Failed {
			notes = append(notes, "Router: could not forward "+k+": "+err.Error())
		}
	default:
		log.Println("[net] router: ports forwarded with UPnP")
	}
	manual := tryUPnP && (rep.Err != nil || len(rep.Failed) > 0)
	if manual {
		fw := "UDP 19132"
		if webPort > 0 {
			fw += " and TCP " + strconv.Itoa(webPort)
		}
		notes = append(notes, "Do it by hand: open your router page (often 192.168.1.1), find \"Port forwarding\" and forward "+fw+" to this PC ("+local+").")
	}
	if rep.ExternalIP != "" && (nat.IsPrivate(rep.ExternalIP) || (publicIP != "" && rep.ExternalIP != publicIP)) {
		notes = append(notes, "Your internet provider does not give you a public address of your own (CGNAT), so players outside your home can NOT reach you directly. Use a tunnel such as playit.gg, or ask your provider for a public IP.")
	}
	for _, l := range lines {
		log.Println(l)
	}
	for _, n := range notes {
		log.Println("[net] !", n)
	}
	if ip == "" {
		log.Println("[net] ! Could not find your public IP. Set \"proxyIp\" in config.json (web section) to the address friends should use.")
	}
}

// webUser: `webuser add <name> <password>` adds a website login to config.json.
func webUser(cfg *config.Config, args []string) {
	if len(args) != 3 || !strings.EqualFold(args[0], "add") {
		log.Println("usage: go run . webuser add <name> <password>")
		return
	}
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(args[1])) + ":" + args[2]))
	h := hex.EncodeToString(sum[:])
	logins := []string{}
	for _, l := range cfg.Web.Logins {
		if strings.EqualFold(l, config.DemoLogin) {
			log.Println("The built-in demo login was removed.")
			continue
		}
		if !strings.EqualFold(l, h) {
			logins = append(logins, l)
		}
	}
	cfg.Web.Logins = append(logins, h)
	if err := cfg.Save(); err != nil {
		log.Println("could not save config.json:", err)
		return
	}
	log.Printf("Login %q added to config.json. Restart the proxy for it to take effect.", strings.ToLower(strings.TrimSpace(args[1])))
}

// playerSource decides what happens to a player who joins the proxy.
//
// With the website on, the player must be verified and is then connected as
// the account selected on the site. It returns the token source to log into
// the server with, or the text to kick the player with.
func playerSource(id login.IdentityData) (oauth2.TokenSource, string) {
	if site == nil {
		src, err := loadSource()
		if err != nil {
			return nil, "Please Add Account first"
		}
		return src, ""
	}
	res := site.Resolve(id.XUID, id.DisplayName)
	switch res.Status {
	case web.StatusNeedVerify:
		return nil, "§cYou are not verified.\n§fYour code is §e" + res.Code +
			"\n§7Enter it on §f" + siteAddr + "/#verify §7and press Verify, then rejoin."
	case web.StatusNoAccount:
		return nil, "§cNo account is selected.\n§7Open §f" + siteAddr + " §7and add or select a Microsoft account, then rejoin."
	case web.StatusRejected:
		return nil, "§cYour Xbox ID could not be read.\n§7Sign in to Xbox Live in Minecraft and try again."
	}
	src, err := account.SourceFor(res.Token, func(b []byte) { site.UpdateToken(res.User, res.AccountID, b) })
	if err != nil {
		log.Printf("account %q of %q could not sign in: %v", res.AccountName, res.User, err)
		return nil, "§cThe selected account (" + res.AccountName + ") could not sign in.\n§7Open " + siteAddr + ", remove it and add it again."
	}
	log.Printf("%s joins as %s", id.DisplayName, res.AccountName)
	return src, ""
}

func addAccount() {
	if site != nil {
		log.Println("Accounts are added on the website now:", siteAddr)
		return
	}
	log.Println("Starting Xbox login...")
	if err := account.Add(); err != nil {
		log.Println("login failed:", err)
		return
	}
	log.Println("Account added. Token saved in the Auth folder.")
	log.Println("The server's resource packs (NPC models) are fetched on every join, no restart needed.")
}

// Console input while the proxy runs: `add` to add an account.
func console() {
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		if strings.EqualFold(strings.TrimSpace(sc.Text()), "add") {
			addAccount()
		}
	}
}

// Servers like to "transfer" a player to another server right after joining.
// If that packet reached the game unchanged, the game would leave the proxy and
// connect to the new server directly (it looks like being kicked). Instead the
// proxy rewrites the transfer so the game reconnects to the PROXY, and it
// remembers the new server for that player's next join.
type pendingTransfer struct {
	addr string
	at   time.Time
}

var transfers sync.Map // player key -> pendingTransfer

func playerKey(id login.IdentityData) string {
	if id.XUID != "" {
		return id.XUID
	}
	return id.DisplayName
}

func takeTransfer(key string) (string, bool) {
	v, ok := transfers.LoadAndDelete(key)
	if !ok {
		return "", false
	}
	t := v.(pendingTransfer)
	if time.Since(t.at) > 90*time.Second {
		return "", false
	}
	return t.addr, true
}

// proxyHost is the address the game should use to reach this proxy again.
// Set LBSG_PROXY_HOST to force one (for example your public IP).
func proxyHost(client *minecraft.Conn) string {
	if v := os.Getenv("LBSG_PROXY_HOST"); v != "" {
		return v
	}
	if a := client.LocalAddr(); a != nil {
		if host, _, err := net.SplitHostPort(a.String()); err == nil {
			if ip := net.ParseIP(host); ip != nil && !ip.IsUnspecified() {
				return host
			}
		}
	}
	if c, err := net.Dial("udp", "8.8.8.8:80"); err == nil {
		defer c.Close()
		if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
			return a.IP.String()
		}
	}
	return "127.0.0.1"
}

func handle(l *minecraft.Listener, client *minecraft.Conn, prof config.Profile) {
	id := client.IdentityData()
	src, kick := playerSource(id)
	if kick != "" {
		log.Printf("rejecting %s: %s", id.DisplayName, strings.SplitN(kick, "\n", 2)[0])
		_ = l.Disconnect(client, kick)
		return
	}

	cd := client.ClientData()
	target := prof.Address
	if a, ok := takeTransfer(playerKey(id)); ok {
		target = a
		log.Printf("%s: following the server's transfer to %s", id.DisplayName, a)
	}
	server, err := dialServer(src, &cd, target)
	if err != nil {
		log.Println("dial:", err, "(raise dialTimeout in main.go if this is a timeout)")
		_ = l.Disconnect(client, "Could not connect to the server")
		return
	}

	done := make(chan struct{}, 2)
	go func() {
		if err := client.StartGame(server.GameData()); err != nil {
			log.Println("start game:", err)
		}
		done <- struct{}{}
	}()
	go func() {
		if err := server.DoSpawn(); err != nil {
			log.Println("do spawn:", err)
		}
		done <- struct{}{}
	}()
	<-done
	<-done

	sess := modules.NewSession(client, server, server.GameData().EntityRuntimeID, prof.Own)
	modules.SetDimension(sess, int32(server.GameData().Dimension))
	modules.SetItems(sess, server.GameData().Items)
	modules.OnJoin(sess)

	// Client -> Server
	go func() {
		defer client.Close()
		defer server.Close()
		for {
			pk, err := client.ReadPacket()
			if err != nil {
				log.Printf("%s: the game left (%v)", id.DisplayName, err)
				return
			}
			if modules.HandleClientPacket(sess, pk) {
				continue // ours: don't forward
			}
			if err := server.WritePacket(pk); err != nil {
				log.Printf("%s: could not send to the server: %v", id.DisplayName, err)
				return
			}
		}
	}()

	// Server -> Client
	go func() {
		defer client.Close()
		defer server.Close()
		for {
			pk, err := server.ReadPacket()
			if err != nil {
				var de minecraft.DisconnectError
				if errors.As(err, &de) {
					log.Printf("%s: the server disconnected you: %s", id.DisplayName, de.Error())
					_ = l.Disconnect(client, de.Error()) // show the player the reason
				} else {
					log.Printf("%s: the server connection ended: %v", id.DisplayName, err)
				}
				return
			}
			if t, ok := pk.(*packet.Transfer); ok {
				addr := net.JoinHostPort(t.Address, strconv.Itoa(int(t.Port)))
				transfers.Store(playerKey(id), pendingTransfer{addr: addr, at: time.Now()})
				host := proxyHost(client)
				_, port, _ := net.SplitHostPort(listenAddr)
				pn, _ := strconv.Atoi(port)
				log.Printf("%s: the server wants to transfer you to %s - sending you back to the proxy (%s:%d) and continuing there", id.DisplayName, addr, host, pn)
				t.Address, t.Port = host, uint16(pn)
			}
			pk = modules.HandleServerPacket(sess, pk)
			if pk == nil {
				continue
			}
			if err := client.WritePacket(pk); err != nil {
				log.Printf("%s: could not send to the game: %v", id.DisplayName, err)
				return
			}
		}
	}()
}

func loadSource() (oauth2.TokenSource, error) {
	return account.Source()
}

// startupPing checks that the configured real server is reachable as the proxy
// starts. It does not block startup or retry, but makes a bad address visible
// immediately instead of leaving it as a silent join failure.
func startupPing(address string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := (minecraft.RakNet{}).PingContext(ctx, address); err != nil {
		log.Printf("[startup] could not reach server %s: %v", address, err)
		return
	}
	log.Printf("[startup] server %s is reachable", address)
}

// authCheck validates the configured account before players start joining.
// Website mode resolves accounts per player, so it has no account to preload.
func authCheck() {
	if site != nil {
		return
	}
	if _, err := loadSource(); err != nil {
		log.Printf("[startup] account not ready: %v", err)
		return
	}
	log.Println("[startup] account authentication is ready")
}

// dialServer opens an authenticated Minecraft connection to the target server.
func dialServer(src oauth2.TokenSource, cd *login.ClientData, target string) (*minecraft.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
	defer cancel()
	dialer := minecraft.Dialer{
		TokenSource: src,
		ErrorLog:    slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	if cd != nil {
		dialer.ClientData = *cd
	}
	return dialer.DialContext(ctx, "raknet", target)
}

// packFetcher gets the server's resource packs for every joining player.
type packFetcher struct {
	addr string
	ours []*resource.Pack // HUD / line packs, sent after the server's (highest priority)

	mu     sync.Mutex
	last   []*resource.Pack // the packs of the most recent successful fetch
	lastAt time.Time        // when that fetch happened
}

// packReuse is how long the packs of the last fetch are reused for the next
// players, so that most joins do not have to connect to the server twice.
const packReuse = 10 * time.Minute

// fetch is called by the listener before it tells a joining client which
// resource packs to download. It logs into the real server right now and takes
// the packs that server sends, so every join gets the server's CURRENT packs.
// If the server can't be reached the packs of the last successful fetch are
// used, so the player can still join.
func (f *packFetcher) fetch(id login.IdentityData, _ login.ClientData, _ []*resource.Pack) []*resource.Pack {
	src, kick := playerSource(id)
	if kick != "" {
		return nil // this player is about to be kicked: don't make them download packs first
	}
	f.mu.Lock()
	fresh := len(f.last) > 0 && time.Since(f.lastAt) < packReuse
	server := f.last
	f.mu.Unlock()
	if fresh {
		log.Printf("%s joined - reusing the server's %d resource pack(s) fetched %s ago", id.DisplayName, len(server), time.Since(f.lastAt).Round(time.Second))
		out := make([]*resource.Pack, 0, len(server)+len(f.ours))
		out = append(out, server...)
		return append(out, f.ours...)
	}
	log.Printf("%s joined - fetching the server's resource packs...", id.DisplayName)
	server = f.fromServer(src)
	f.mu.Lock()
	if server != nil {
		f.last = server
		f.lastAt = time.Now()
	} else {
		server = f.last
		if len(server) > 0 {
			log.Printf("resource packs: using the %d pack(s) from the last successful fetch", len(server))
		}
	}
	f.mu.Unlock()

	out := make([]*resource.Pack, 0, len(server)+len(f.ours))
	out = append(out, server...)
	return append(out, f.ours...) // last = highest priority
}

func (f *packFetcher) fromServer(src oauth2.TokenSource) []*resource.Pack {
	conn, err := dialServer(src, nil, f.addr)
	if err != nil {
		log.Println("resource packs: could not reach the server:", err)
		return nil
	}
	defer conn.Close()
	packs := conn.ResourcePacks()
	log.Printf("resource packs: got %d pack(s) from the server", len(packs))
	return packs
}
