package modules

import (
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-gl/mathgl/mgl32"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// ---------------------------------------------------------------------------
// /.mine autosell  - two modes
//
//	/.mine autosell on|off
//	/.mine autosell command   sends /sell when enough slots are used
//	/.mine autosell menu      holds the menu book, right-clicks it, presses
//	                          "Sell All Blocks" in the Prison menu, then goes
//	                          back to the pickaxe - the miner keeps going
//	/.mine autosell inventory <1-34>   slots used that trigger a sale
//
// The same book menu is used to go to your mine: "Teleport to Mine <grade>".
// After a sale: "Sold 128 Stone blocks and 64 Coal Ore blocks".
//
// Also in this file: the inventory mirror (so the proxy keeps knowing which
// slot holds the pickaxe / book after you move items) and the pickaxe +
// durability reading used by auto-repair.
// ---------------------------------------------------------------------------

const (
	sellCooldown   = 10 * time.Second // minimum time between two sells
	sellRetryAfter = 30 * time.Second // wait after a failed menu sell
)

// menuSell is the state of one "menu" sell. Everything runs from the client's
// PlayerAuthInput ticks while the grade miner is in its mining phase.
type menuSell struct {
	kind     int    // menuSellKind or menuTeleportKind
	label    string // teleport: the button text to press (lower case)
	stage    int    // 0 idle, 1 hold the book, 2 right-click, 3 wait for the menu, 4 answered, 5 back to the pickaxe, 6 looking for the book
	at       time.Time
	deadline time.Time
	slot     int // hotbar slot of the book
	back     int // hotbar slot to return to (the pickaxe)
	tries    int
	grace    time.Time // a late duplicate of the menu is still answered until here
}

// menuStageFind: the book is being looked for (the inventory may still be arriving).
const menuStageFind = 6

const (
	menuSellKind     = iota // press "Sell All Blocks"
	menuTeleportKind        // press "Teleport to Mine <grade>"
)

func (g *gradeState) sellDetail() string {
	return g.sellMode + " " + strconv.Itoa(g.sellAt)
}

func (s *Session) gradeCmdAutosell(args []string) {
	g := &s.grade
	if g.sellMode == "" {
		g.sellMode = "command"
	}
	if g.sellAt <= 0 {
		g.sellAt = defaultSellSlots
	}
	if len(args) == 0 {
		state := "OFF"
		if g.autosell {
			state = "ON"
		}
		s.Reply(fmt.Sprintf("AutoSell is %s (%s mode, sells at %d slots)", state, g.sellMode, g.sellAt))
		return
	}
	switch strings.ToLower(args[0]) {
	case "on":
		g.autosell = true
		g.nextSell = time.Time{}
		s.Toggled("AutoSell", g.sellDetail(), true)
	case "off":
		g.autosell = false
		s.menuSellCancel()
		s.Toggled("AutoSell", "", false)
	case "command", "cmd", "menu":
		mode := strings.ToLower(args[0])
		if mode == "cmd" {
			mode = "command"
		}
		if mode != g.sellMode {
			s.menuSellCancel()
		}
		g.sellMode = mode
		g.autosell = true
		g.nextSell = time.Time{}
		s.Toggled("AutoSell", g.sellDetail(), true)
		if mode == "menu" && s.findMenuBook() < 0 {
			s.Err("No menu book found in the hotbar right now (" + s.noBookMessage() + ")")
		}
	case "inventory", "inv", "slots":
		if len(args) < 2 {
			s.Err("Usage: /.mine autosell inventory <1-34>")
			return
		}
		n, ok := parseRange(args[1], 1, 34)
		if !ok {
			s.Err("Inventory must be 1 to 34 slots")
			return
		}
		g.sellAt = n
		s.Reply(fmt.Sprintf("AutoSell sells at %d used slots", n))
		if g.autosell {
			s.Refresh("AutoSell", g.sellDetail())
		}
	default:
		s.Err("Usage: /.mine autosell on|off | command | menu | inventory <1-34>")
	}
}

// ---- finding the menu book ----

func (s *Session) isMenuBook(it protocol.ItemInstance) bool {
	if itemEmpty(it) {
		return false
	}
	if strings.Contains(s.baseItemName(it), "book") {
		return true
	}
	d := itemDisplayName(it)
	return strings.Contains(d, "menu") || strings.Contains(d, "book")
}

// findMenuBook returns the hotbar slot of the menu book (-1 if none). A slot
// pinned with /.mine book <slot> always wins; a book whose name says "menu"
// wins over any other book.
func (s *Session) findMenuBook() int {
	if p := s.grade.bookPin; p >= 0 && p < 9 && !itemEmpty(s.inv.slots[p]) {
		return p
	}
	first := -1
	for i := 0; i < 9; i++ {
		it := s.inv.slots[i]
		if !s.isMenuBook(it) {
			continue
		}
		if strings.Contains(itemDisplayName(it), "menu") {
			return i
		}
		if first < 0 {
			first = i
		}
	}
	return first
}

// bookInInventory: a book that sits in the main inventory (not the hotbar).
func (s *Session) bookInInventory() int {
	for i := 9; i < 36; i++ {
		if s.isMenuBook(s.inv.slots[i]) {
			return i
		}
	}
	return -1
}

// noBookMessage explains why no book was found (and logs the whole inventory).
func (s *Session) noBookMessage() string {
	var b strings.Builder
	for i := 0; i < 36; i++ {
		if it := s.inv.slots[i]; !itemEmpty(it) {
			fmt.Fprintf(&b, " [%d]=%s(id %d, %q, %s ago)", i, s.baseItemName(it), it.Stack.ItemType.NetworkID, itemDisplayName(it), time.Since(s.inv.stamp[i]).Round(time.Second))
		}
	}
	log.Printf("[menu] no book found. Inventory as the proxy sees it:%s", b.String())
	if i := s.bookInInventory(); i >= 0 {
		return fmt.Sprintf("the menu book is in your inventory (slot %d) but not in the hotbar - move it into the hotbar.", i-8)
	}
	return "no menu book found in the hotbar. Hotbar as I see it: " + s.bmHotbarList() + "  (if it is there, pin it: /.mine book <1-9>)"
}

// gradeCmdPin: /.mine book <1-9|auto> and /.mine pickaxe <1-9|auto>.
func (s *Session) gradeCmdPin(what string, args []string) {
	g := &s.grade
	pin := &g.bookPin
	name := "Menu book"
	if what == "pickaxe" {
		pin, name = &g.pickPin, "Pickaxe"
	}
	if len(args) == 0 {
		if *pin < 0 {
			s.Reply(name + ": found automatically (pin a slot with /.mine " + what + " <1-9>)")
		} else {
			s.Reply(fmt.Sprintf("%s: hotbar slot %d", name, *pin+1))
		}
		return
	}
	if strings.EqualFold(args[0], "auto") {
		*pin = -1
		s.Reply(name + ": found automatically")
		return
	}
	n, ok := parseRange(args[0], 1, 9)
	if !ok {
		s.Err("Slot must be 1-9 (or auto)")
		return
	}
	*pin = n - 1
	s.Good(fmt.Sprintf("%s: hotbar slot %d", name, n))
}

// ---- the menu sell itself ----

// menuStart begins a book-menu action (sell or teleport). It first looks for
// the book for a few seconds (the inventory may still be arriving after a
// teleport) - see menuSellTick, stage menuStageFind.
func (s *Session) menuStart(kind int, label string) bool {
	now := time.Now()
	s.grade.ms = menuSell{kind: kind, label: label, stage: menuStageFind, at: now, deadline: now.Add(5 * time.Second), slot: -1, back: -1}
	return true
}

func (s *Session) menuSellStart() {
	g := &s.grade
	now := time.Now()
	s.menuStart(menuSellKind, "sell all")
	g.nextSell = now.Add(sellCooldown)
}

// menuTeleportStart: open the book and press "Teleport to Mine <grade>".
func (s *Session) menuTeleportStart() {
	g := &s.grade
	letter := g.grade
	if letter == "" && g.hasDef {
		letter = g.def.Grade
	}
	s.menuStart(menuTeleportKind, "teleport to mine "+strings.ToLower(letter))
	g.phase, g.phaseStart = gpMenuTP, time.Now()
}

func (s *Session) menuSellFail(msg string) {
	g := &s.grade
	kind := g.ms.kind
	if g.ms.back >= 0 && s.inv.held != g.ms.back {
		s.selectHotbar(g.ms.back)
	}
	g.ms.stage = 0
	if kind == menuTeleportKind {
		s.gradeFail(msg)
		return
	}
	s.Err("AutoSell: " + msg)
	g.sellSnap = nil
	g.nextSell = time.Now().Add(sellRetryAfter)
}

// menuSellCancel stops a running menu action (autosell turned off / mode changed / miner stopped).
func (s *Session) menuSellCancel() {
	g := &s.grade
	if g.ms.stage == 0 {
		return
	}
	if s.inv.held != g.ms.back {
		s.selectHotbar(g.ms.back)
	}
	g.ms.stage = 0
}

func (s *Session) menuSellTick(p *packet.PlayerAuthInput) {
	g := &s.grade
	ms := &g.ms
	now := time.Now()
	switch ms.stage {
	case menuStageFind:
		slot := s.findMenuBook()
		if slot < 0 {
			if now.After(ms.deadline) {
				s.menuSellFail(s.noBookMessage())
			}
			return
		}
		back := s.findPickaxe()
		if back < 0 {
			back = s.inv.held
		}
		// drop the block we are breaking right now; the miner picks a new one afterwards
		if m := &s.mine; m.hasTarget {
			s.sendPlayerAction(protocol.PlayerActionAbortBreak, m.target, m.face)
			m.hasTarget = false
		}
		ms.slot, ms.back, ms.stage, ms.at = slot, back, 1, now

	case 1: // hold the book
		if now.Before(ms.at) {
			return
		}
		if !s.isMenuBook(s.inv.slots[ms.slot]) {
			s.menuSellFail("the menu book is no longer in that hotbar slot.")
			return
		}
		s.selectHotbar(ms.slot)
		ms.stage, ms.at = 2, now.Add(250*time.Millisecond)

	case 2: // right-click it
		if now.Before(ms.at) {
			return
		}
		use := protocol.UseItemTransactionData{
			ActionType:       protocol.UseItemActionClickAir,
			TriggerType:      protocol.TriggerTypePlayerInput,
			HotBarSlot:       int32(ms.slot),
			HeldItem:         s.inv.slots[ms.slot],
			Position:         mgl32.Vec3{p.Position[0], p.Position[1], p.Position[2]},
			ClickedPosition:  mgl32.Vec3{},
			ClientPrediction: protocol.ClientPredictionSuccess,
		}
		cp := use
		s.WriteServer(&packet.InventoryTransaction{TransactionData: &cp})
		// servers with server-authoritative item use read it from the input packet
		p.InputData.Set(packet.InputFlagPerformItemInteraction)
		p.ItemInteractionData = protocol.Option(use)
		ms.stage, ms.deadline = 3, now.Add(3*time.Second)

	case 3: // wait for the menu (menuSellForm moves on to stage 4)
		if now.After(ms.deadline) {
			ms.tries++
			if ms.tries >= 2 {
				s.menuSellFail("the menu did not open after right-clicking the book (is that the right item?).")
				return
			}
			ms.stage, ms.at = 2, now
		}

	case 4: // button pressed: give the server a moment
		if now.Before(ms.at) {
			return
		}
		ms.stage = 5

	case 5: // back to the pickaxe, the miner carries on
		if s.inv.held != ms.back {
			s.selectHotbar(ms.back)
		}
		ms.stage = 0
		ms.grace = now.Add(1500 * time.Millisecond)
		if ms.kind == menuTeleportKind {
			// now wait (silently) until we are at the mine
			g.phase, g.checks, g.nextCheck = gpCheckMine, 0, now.Add(time.Second)
			return
		}
		g.nextSell = now.Add(sellCooldown)
	}
}

// menuSellForm answers the Prison menu while a menu action is running. It
// runs with s.mu held and returns true when the form was handled (the player
// never sees it).
func (s *Session) menuSellForm(p *packet.ModalFormRequest) bool {
	g := &s.grade
	ms := &g.ms
	now := time.Now()
	if !(ms.stage >= 3 || now.Before(ms.grace)) {
		return false
	}
	want := ms.label
	if want == "" {
		want = "sell all"
	}
	resp, ok, labels := menuFormResponse(p.FormData, want)
	if !ok {
		if ms.stage < 3 {
			return false // not our menu: let the player see it
		}
		s.WriteServer(&packet.ModalFormResponse{FormID: p.FormID, CancelReason: protocol.Option(uint8(packet.ModalFormCancelReasonUserClosed))})
		log.Printf("[menu] opened but has no %q button. Buttons: %q", want, labels)
		if ms.kind == menuTeleportKind {
			s.menuSellFail("the menu has no \"Teleport to Mine " + strings.ToUpper(g.grade) + "\" button - is grade " + strings.ToUpper(g.grade) + " unlocked?")
		} else {
			s.menuSellFail("the menu has no \"Sell All Blocks\" button (see the console for the buttons it has).")
		}
		return true
	}
	s.WriteServer(&packet.ModalFormResponse{FormID: p.FormID, ResponseData: protocol.Option(resp)})
	log.Printf("[menu] pressed button %s (%s)", string(resp), want)
	if ms.stage == 3 {
		ms.stage, ms.at = 4, now.Add(500*time.Millisecond)
	}
	return true
}

// menuFormResponse finds the button of a menu form whose text contains want
// (lower case) and returns the answer to send (the button's index).
func menuFormResponse(data []byte, want string) (resp []byte, ok bool, labels []string) {
	var f map[string]interface{}
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, false, nil
	}
	buttons, _ := f["buttons"].([]interface{})
	for i, b := range buttons {
		bm, _ := b.(map[string]interface{})
		t, _ := bm["text"].(string)
		t = strings.Join(strings.Fields(strings.ToLower(stripColors(t))), " ")
		labels = append(labels, t)
		if !ok && strings.Contains(t, want) {
			resp, ok = []byte(strconv.Itoa(i)), true
		}
	}
	return resp, ok, labels
}

// ---- what was sold ----

type sellSnapshot struct {
	counts map[string]int // item name -> how many before the sale
	at     time.Time
}

// invCounts totals the player's items by name.
func (s *Session) invCounts() map[string]int {
	out := map[string]int{}
	for i := 0; i < 36; i++ {
		it := s.inv.slots[i]
		if itemEmpty(it) {
			continue
		}
		name := s.baseItemName(it)
		if name == "" {
			name = "item " + strconv.Itoa(int(it.Stack.ItemType.NetworkID))
		}
		out[name] += int(it.Stack.Count)
	}
	return out
}

// sellSnapshotNow remembers the inventory just before a sale.
func (s *Session) sellSnapshotNow() {
	s.grade.sellSnap = &sellSnapshot{counts: s.invCounts(), at: time.Now()}
}

func prettyItem(name string) string {
	words := strings.Fields(strings.ReplaceAll(name, "_", " "))
	for i, w := range words {
		words[i] = strings.ToUpper(w[:1]) + w[1:]
	}
	return strings.Join(words, " ")
}

// sellMessage: "Sold 128 Stone blocks and 64 Coal Ore blocks".
func sellMessage(sold map[string]int) string {
	type kv struct {
		name string
		n    int
	}
	var list []kv
	for k, v := range sold {
		if v > 0 {
			list = append(list, kv{k, v})
		}
	}
	if len(list) == 0 {
		return ""
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].n != list[j].n {
			return list[i].n > list[j].n
		}
		return list[i].name < list[j].name
	})
	parts := make([]string, len(list))
	for i, e := range list {
		parts[i] = fmt.Sprintf("%d %s blocks", e.n, prettyItem(e.name))
	}
	if len(parts) == 1 {
		return "Sold " + parts[0]
	}
	return "Sold " + strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

// sellReportTick (once a second): when the inventory has been updated after a
// sale, tell the player what was sold.
func (s *Session) sellReportTick(now time.Time) {
	g := &s.grade
	sn := g.sellSnap
	if sn == nil || now.Sub(sn.at) < 2500*time.Millisecond {
		return
	}
	fresh := false
	for i := 0; i < 36; i++ {
		if s.inv.stamp[i].After(sn.at) {
			fresh = true
			break
		}
	}
	if !fresh {
		if now.Sub(sn.at) > 8*time.Second {
			g.sellSnap = nil // the server never sent a new inventory: nothing to report
		}
		return
	}
	g.sellSnap = nil
	after := s.invCounts()
	sold := map[string]int{}
	for name, before := range sn.counts {
		if d := before - after[name]; d > 0 {
			sold[name] = d
		}
	}
	if msg := sellMessage(sold); msg != "" {
		s.Good(msg)
	}
}

// ---- inventory mirror ----
//
// The server sends the full inventory only now and then. Moving items around
// yourself (ItemStackRequest -> ItemStackResponse) is not sent back as items,
// so without this the proxy would keep thinking the pickaxe is in its old slot.

// invSet stores an item in a slot (0-8 hotbar, 9-35 inventory) and remembers when.
func (s *Session) invSet(idx int, it protocol.ItemInstance) {
	if idx < 0 || idx >= 36 {
		return
	}
	s.inv.slots[idx] = it
	s.inv.stamp[idx] = time.Now()
}

// invLoc maps a container slot of a stack request to our slot numbers
// (-1 = the item on the cursor). ok is false for containers we do not track.
func invLoc(info protocol.StackRequestSlotInfo) (idx int, ok bool) {
	slot := int(info.Slot)
	switch info.Container.ContainerID {
	case protocol.ContainerHotBar:
		if slot < 9 {
			return slot, true
		}
	case protocol.ContainerInventory:
		if slot+9 < 36 {
			return slot + 9, true
		}
	case protocol.ContainerCombinedHotBarAndInventory:
		if slot < 36 {
			return slot, true
		}
	case protocol.ContainerCursor:
		return -1, true
	}
	return 0, false
}

func (s *Session) invGet(idx int) protocol.ItemInstance {
	if idx == -1 {
		return s.inv.cursor
	}
	return s.inv.slots[idx]
}

func (s *Session) invPut(idx int, it protocol.ItemInstance) {
	if idx == -1 {
		s.inv.cursor = it
		return
	}
	s.invSet(idx, it)
}

func itemEmpty(it protocol.ItemInstance) bool {
	return it.Stack.ItemType.NetworkID == 0 || it.Stack.Count == 0
}

func (s *Session) invMove(src, dst protocol.StackRequestSlotInfo, n int) {
	si, ok1 := invLoc(src)
	di, ok2 := invLoc(dst)
	if !ok1 || !ok2 || n <= 0 {
		return
	}
	from := s.invGet(si)
	if itemEmpty(from) {
		return
	}
	if n > int(from.Stack.Count) {
		n = int(from.Stack.Count)
	}
	to := s.invGet(di)
	switch {
	case itemEmpty(to):
		moved := from
		moved.Stack.Count = uint16(n)
		s.invPut(di, moved)
	case to.Stack.ItemType.NetworkID == from.Stack.ItemType.NetworkID:
		to.Stack.Count += uint16(n)
		s.invPut(di, to)
	default:
		return
	}
	rest := from
	rest.Stack.Count -= uint16(n)
	if rest.Stack.Count == 0 {
		rest = protocol.ItemInstance{}
	}
	s.invPut(si, rest)
}

func (s *Session) invRemove(src protocol.StackRequestSlotInfo, n int) {
	si, ok := invLoc(src)
	if !ok {
		return
	}
	it := s.invGet(si)
	if itemEmpty(it) {
		return
	}
	if n >= int(it.Stack.Count) {
		s.invPut(si, protocol.ItemInstance{})
		return
	}
	it.Stack.Count -= uint16(n)
	s.invPut(si, it)
}

func (s *Session) invSwap(a, b protocol.StackRequestSlotInfo) {
	ai, ok1 := invLoc(a)
	bi, ok2 := invLoc(b)
	if !ok1 || !ok2 {
		return
	}
	x, y := s.invGet(ai), s.invGet(bi)
	s.invPut(ai, y)
	s.invPut(bi, x)
}

func (s *Session) applyStackAction(a protocol.StackRequestAction) {
	switch act := a.(type) {
	case *protocol.TakeStackRequestAction:
		s.invMove(act.Source, act.Destination, int(act.Count))
	case *protocol.PlaceStackRequestAction:
		s.invMove(act.Source, act.Destination, int(act.Count))
	case *protocol.SwapStackRequestAction:
		s.invSwap(act.Source, act.Destination)
	case *protocol.DropStackRequestAction:
		s.invRemove(act.Source, int(act.Count))
	case *protocol.DestroyStackRequestAction:
		s.invRemove(act.Source, int(act.Count))
	case *protocol.ConsumeStackRequestAction:
		s.invRemove(act.Source, int(act.Count))
	}
}

// recordStackRequests remembers what the client asked for (client -> server).
func (s *Session) recordStackRequests(pk *packet.ItemStackRequest) {
	if s.inv.pending == nil || len(s.inv.pending) > 64 {
		s.inv.pending = map[int32][]protocol.StackRequestAction{}
	}
	for _, r := range pk.Requests {
		s.inv.pending[r.RequestID] = r.Actions
	}
}

// applyStackResponses applies the accepted requests (server -> client).
func (s *Session) applyStackResponses(pk *packet.ItemStackResponse) {
	for _, r := range pk.Responses {
		acts, ok := s.inv.pending[r.RequestID]
		if !ok {
			continue
		}
		delete(s.inv.pending, r.RequestID)
		if r.Status != protocol.ItemStackResponseStatusOK {
			continue
		}
		for _, a := range acts {
			s.applyStackAction(a)
		}
	}
}

// ---- pickaxe + durability ----

// baseItemName is the item's real name ("diamond_pickaxe"), without the
// namespace and without the custom display name.
func (s *Session) baseItemName(it protocol.ItemInstance) string {
	if it.Stack.ItemType.NetworkID == 0 {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(s.itemNames[it.Stack.ItemType.NetworkID]), "minecraft:")
}

// itemDisplayName is the custom name of an item (lower case, no colour codes).
func itemDisplayName(it protocol.ItemInstance) string {
	if disp, ok := it.Stack.NBTData["display"].(map[string]interface{}); ok {
		if n, ok := disp["Name"].(string); ok {
			return strings.ToLower(stripColors(n))
		}
	}
	return ""
}

func (s *Session) isPickaxe(it protocol.ItemInstance) bool {
	if itemEmpty(it) {
		return false
	}
	base := s.baseItemName(it)
	if base == "" { // id missing from the item table: judge by the custom name
		return strings.Contains(itemDisplayName(it), "pickaxe")
	}
	return strings.Contains(base, "pickaxe")
}

// findPickaxe returns the first hotbar slot that holds a pickaxe (-1 if none).
func (s *Session) findPickaxe() int {
	if p := s.grade.pickPin; p >= 0 && p < 9 && !itemEmpty(s.inv.slots[p]) {
		return p
	}
	for i := 0; i < 9; i++ {
		if s.isPickaxe(s.inv.slots[i]) {
			return i
		}
	}
	return -1
}

// nbtDamage reads the "Damage" tag of an item (found=false if it has none).
func nbtDamage(it protocol.ItemInstance) (dmg int, found bool) {
	v, ok := it.Stack.NBTData["Damage"]
	if !ok {
		return 0, false
	}
	switch d := v.(type) {
	case int32:
		return int(d), true
	case int16:
		return int(d), true
	case int64:
		return int(d), true
	case int:
		return d, true
	case uint8:
		return int(d), true
	case float32:
		return int(d), true
	case float64:
		return int(d), true
	}
	return 0, false
}

type durInfo struct{ pct, dmg, max int }

// durability reads the remaining durability of the pickaxe in a hotbar slot.
// ok is false when it cannot be read reliably (custom / unbreakable pickaxe),
// so the proxy never repairs because of a number it does not trust.
func (s *Session) durability(slot int) (durInfo, bool) {
	g := &s.grade
	it := s.inv.slots[slot]
	base := s.baseItemName(it)
	max, known := 0, false
	if strings.HasSuffix(base, "_pickaxe") {
		max, known = maxDurability[strings.TrimSuffix(base, "_pickaxe")]
	}
	if !known {
		if !g.durWarned {
			g.durWarned = true
			s.Err("Auto-repair: can't read the durability of this pickaxe type (only vanilla pickaxes are known).")
			log.Printf("[grade] unknown pickaxe type %q - cannot read durability", base)
		}
		return durInfo{}, false
	}
	if u, ok := it.Stack.NBTData["Unbreakable"]; ok {
		switch b := u.(type) {
		case uint8:
			if b != 0 {
				return durInfo{}, false
			}
		case bool:
			if b {
				return durInfo{}, false
			}
		}
	}
	dmg, found := nbtDamage(it)
	if !found {
		if md := int(it.Stack.ItemType.MetadataValue); md > 0 && md <= max {
			dmg = md
		}
	}
	if dmg < 0 || dmg > max {
		if !g.durWarned {
			g.durWarned = true
			s.Err(fmt.Sprintf("Auto-repair: this pickaxe reports damage %d but a %s only has %d durability - it uses custom durability, so I can't read it.", dmg, base, max))
			log.Printf("[grade] %s damage %d > max %d - custom durability, ignoring", base, dmg, max)
		}
		return durInfo{}, false
	}
	return durInfo{pct: (max - dmg) * 100 / max, dmg: dmg, max: max}, true
}

func (s *Session) durabilityPct(slot int) (int, bool) {
	d, ok := s.durability(slot)
	return d.pct, ok
}

// invMarkRepaired sets the remembered damage of a slot to 0. Used after the
// repair dialogue when the server does not send the repaired pickaxe back.
func (s *Session) invMarkRepaired(slot int) {
	it := s.inv.slots[slot]
	nbt := make(map[string]any, len(it.Stack.NBTData)+1)
	for k, v := range it.Stack.NBTData {
		nbt[k] = v
	}
	nbt["Damage"] = int32(0)
	it.Stack.NBTData = nbt
	s.invSet(slot, it)
}
