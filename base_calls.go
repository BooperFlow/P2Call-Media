package main

import (
	"encoding/json"
	"maps"
	"math/rand/v2"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Просьбы, на которые отвечает база. Названия, доводы и отказы те же, что у функций в
// supabase/migrations: для P2Call разницы нет.

type caller struct {
	*Base
	me *Account
}

type procedure func(c *caller, ask json.RawMessage) (any, error)

// on разбирает доводы и зовёт функцию.
func on[T any](do func(c *caller, ask T) (any, error)) procedure {
	return func(c *caller, raw json.RawMessage) (any, error) {
		var ask T
		if len(raw) > 0 && json.Unmarshal(raw, &ask) != nil {
			return nil, wrong("bad_request")
		}
		return do(c, ask)
	}
}

type none struct{}

var procedures = map[string]procedure{
	"me":              on(func(c *caller, _ none) (any, error) { return profile(c.me), nil }),
	"set_name":        on(setName),
	"register_device": on(registerDevice),
	"remove_device":   on(removeDevice),
	"my_devices":      on(myDevices),
	"find_user":       on(findUser),
	"people":          on(somePeople),
	"set_blocked":     on(setBlocked),
	"my_contacts":     on(myContacts),
	"set_contact":     on(setContact),
	"my_notebook":     on(myNotebook),
	"set_notebook":    on(setNotebook),
	"delete_account":  on(func(c *caller, _ none) (any, error) { c.remove(c.me); return nil, nil }),
	"signal":          on(signalDevice),
	"join_relays":     on(joinRelays),
	"leave_relays":    on(leaveRelays),
	"signal_relay":    on(signalRelay),
	"ice_servers":     on(iceServers),
	"my_servers":      on(myServers),
	"create_server":   on(createServer),
	"join_server":     on(joinServer),
	"leave_server":    on(leaveServer),
	"delete_server":   on(deleteServer),
	"rename_server":   on(renameServer),
	"set_server_face": on(setServerFace),
	"renew_invite":    on(renewInvite),
	"kick_member":     on(kickMember),
	"create_channel":  on(createChannel),
	"rename_channel":  on(renameChannel),
	"delete_channel":  on(deleteChannel),
	"rekey_server":    on(rekeyServer),
	"grant_server":    on(grantServer),
	"my_grants":       on(myGrants),
	"show_pass":       on(showPass),
}

func (b *Base) call(name, token string, ask json.RawMessage) (any, error) {
	if name == "p2call_version" {
		return 1, nil
	}
	do := procedures[name]
	if do == nil {
		return nil, &Trouble{404, "PGRST202", "no such function: " + name}
	}
	return b.do(func() (any, error) {
		me, _, err := b.who(token)
		if err != nil {
			return nil, err
		}
		return do(&caller{b, me}, ask)
	})
}

func profile(one *Account) map[string]any {
	return map[string]any{"id": one.ID, "username": one.Login, "name": one.Name}
}

func millis(at time.Time) int64 { return at.UnixMilli() }

func (c *caller) pay(bucket string, cost, limit int, seconds int) error {
	return c.spend(c.me.ID, bucket, cost, limit, time.Duration(seconds)*time.Second)
}

func (c *caller) own(device string) error {
	if device == "" || c.devices[device] != c.me.ID {
		return denied("unknown_device")
	}
	return nil
}

func (c *caller) ownHall(id string) (*Hall, error) {
	if hall := c.halls[id]; hall != nil && hall.Owner == c.me.ID {
		return hall, nil
	}
	return nil, denied("owner_only")
}

// manage — владелец меняет свой сервер.
func (c *caller) manage(id string) (*Hall, error) {
	if err := c.pay("manage", 1, 120, 60); err != nil {
		return nil, err
	}
	return c.ownHall(id)
}

func (c *caller) changed(hall *Hall) {
	c.touchHall(hall)
	c.tellHall(hall)
}

func member(hall *Hall, user string) bool {
	return slices.ContainsFunc(hall.Members, func(one Member) bool { return one.ID == user })
}

func fits(text string, most int) bool {
	long := utf8.RuneCountInString(text)
	return long >= 1 && long <= most
}

func goodTitle(text string) bool {
	return fits(text, 60) || fits(text, 500) && sealText.MatchString(text)
}

// ------------------------------------------------------------------ люди и устройства

func setName(c *caller, ask struct {
	Name string `json:"p_name"`
}) (any, error) {
	if err := c.pay("profile", 1, 20, 60); err != nil {
		return nil, err
	}
	name := strings.Trim(ask.Name, " ")
	if !fits(name, 40) {
		return nil, wrong("bad_request")
	}
	c.me.Name = name
	c.touchAccount(c.me)
	return nil, nil
}

func (b *Base) dropDevice(one *Account, id string) {
	for i, device := range one.Devices {
		if device.ID == id {
			delete(b.keys, device.Key)
			one.Devices = slices.Delete(slices.Clone(one.Devices), i, i+1)
			b.touchAccount(one)
			break
		}
	}
	delete(b.devices, id)
	delete(b.helpers, id)
	for _, hall := range b.halls {
		_, had := hall.Passes[id]
		delete(hall.Passes, id)
		before := len(hall.Grants)
		hall.Grants = slices.DeleteFunc(hall.Grants, func(g Grant) bool { return g.Device == id || g.From == id })
		if had || len(hall.Grants) != before {
			b.touchHall(hall)
		}
	}
}

func registerDevice(c *caller, ask struct {
	Key string `json:"p_key"`
}) (any, error) {
	if err := c.pay("devices", 1, 30, 3600); err != nil {
		return nil, err
	}
	if !keyText.MatchString(ask.Key) {
		return nil, wrong("bad_request")
	}
	now := time.Now()
	id := c.keys[ask.Key]
	if id != "" && c.devices[id] != c.me.ID {
		return nil, denied("key_taken")
	}
	if id == "" {
		id = newID()
		c.me.Devices = append(c.me.Devices, Device{ID: id, Key: ask.Key, Created: now})
		c.devices[id], c.keys[ask.Key] = c.me.ID, id
	}
	for i := range c.me.Devices {
		if c.me.Devices[i].ID == id {
			c.me.Devices[i].Seen = now
		}
	}
	c.touchAccount(c.me)
	// Старые устройства сверх десяти забываются.
	list := slices.Clone(c.me.Devices)
	sort.Slice(list, func(i, j int) bool { return list[i].Seen.After(list[j].Seen) })
	for _, old := range list[min(len(list), mostDevices):] {
		c.dropDevice(c.me, old.ID)
	}
	return id, nil
}

func removeDevice(c *caller, ask struct {
	Device string `json:"p_device"`
}) (any, error) {
	if c.own(ask.Device) == nil {
		c.dropDevice(c.me, ask.Device)
	}
	return nil, nil
}

func myDevices(c *caller, _ none) (any, error) {
	list := slices.Clone(c.me.Devices)
	sort.Slice(list, func(i, j int) bool { return list[i].Seen.After(list[j].Seen) })
	all := []any{}
	for _, one := range list {
		all = append(all, map[string]any{"id": one.ID, "key": one.Key, "created": millis(one.Created), "seen": millis(one.Seen)})
	}
	return all, nil
}

func findUser(c *caller, ask struct {
	Login string `json:"p_login"`
}) (any, error) {
	if err := c.pay("find", 1, 30, 60); err != nil {
		return nil, err
	}
	if one := c.logins[strings.ToLower(strings.TrimSpace(ask.Login))]; one != nil {
		return profile(one), nil
	}
	return nil, nil
}

func somePeople(c *caller, ask struct {
	Users []string `json:"p_users"`
}) (any, error) {
	if err := c.pay("people", 1, 600, 60); err != nil {
		return nil, err
	}
	if len(ask.Users) > 200 {
		return nil, overdone("too_many")
	}
	all, seen := []any{}, map[string]bool{}
	for _, id := range ask.Users {
		one := c.accounts[id]
		if one == nil || seen[id] {
			continue
		}
		seen[id] = true
		devices := []any{}
		for _, device := range one.Devices {
			devices = append(devices, map[string]any{"id": device.ID, "key": device.Key})
		}
		card := profile(one)
		card["devices"] = devices
		all = append(all, card)
	}
	return all, nil
}

func setBlocked(c *caller, ask struct {
	User    string `json:"p_user"`
	Blocked bool   `json:"p_blocked"`
}) (any, error) {
	if err := c.pay("blocks", 1, 120, 60); err != nil {
		return nil, err
	}
	at := slices.Index(c.me.Blocks, ask.User)
	switch {
	case ask.Blocked && at < 0:
		if len(c.me.Blocks) >= 5000 {
			return nil, overdone("too_many")
		}
		if c.accounts[ask.User] == nil {
			return nil, wrong("bad_request")
		}
		c.me.Blocks = append(c.me.Blocks, ask.User)
	case !ask.Blocked && at >= 0:
		c.me.Blocks = slices.Delete(slices.Clone(c.me.Blocks), at, at+1)
	default:
		return nil, nil
	}
	c.touchAccount(c.me)
	return nil, nil
}

func (c *caller) noNotebook() error {
	if c.books[c.me.ID] != nil {
		return &Trouble{400, "55000", "notebook"}
	}
	return nil
}

func myContacts(c *caller, _ none) (any, error) {
	if err := c.noNotebook(); err != nil {
		return nil, err
	}
	all := []any{}
	for _, one := range c.me.Contacts {
		if person := c.accounts[one.ID]; person != nil {
			card := profile(person)
			card["blocked"], card["at"] = slices.Contains(c.me.Blocks, one.ID), millis(one.At)
			all = append(all, card)
		}
	}
	return all, nil
}

func setContact(c *caller, ask struct {
	User string `json:"p_user"`
	On   bool   `json:"p_on"`
}) (any, error) {
	if err := c.noNotebook(); err != nil {
		return nil, err
	}
	if err := c.pay("contacts", 1, 1200, 60); err != nil {
		return nil, err
	}
	at := slices.IndexFunc(c.me.Contacts, func(one Contact) bool { return one.ID == ask.User })
	switch {
	case ask.On && at < 0:
		if len(c.me.Contacts) >= 1000 {
			return nil, overdone("too_many")
		}
		if c.accounts[ask.User] == nil || ask.User == c.me.ID {
			return nil, nil
		}
		c.me.Contacts = append(c.me.Contacts, Contact{ask.User, time.Now()})
	case !ask.On && at >= 0:
		c.me.Contacts = slices.Delete(slices.Clone(c.me.Contacts), at, at+1)
	default:
		return nil, nil
	}
	c.touchAccount(c.me)
	c.tellUser(c.me.ID, "contacts", none{})
	return nil, nil
}

func myNotebook(c *caller, ask struct {
	Known int64 `json:"p_known"`
}) (any, error) {
	if err := c.pay("contacts", 1, 1200, 60); err != nil {
		return nil, err
	}
	blocked := append([]string{}, c.me.Blocks...)
	page := map[string]any{"version": 0, "sealed": nil, "age": 0, "blocked": blocked}
	if book := c.books[c.me.ID]; book != nil {
		page["version"], page["age"] = book.Version, int64(time.Since(book.Changed).Seconds())
		if book.Version != ask.Known {
			page["sealed"] = book.Sealed
		}
	}
	return page, nil
}

func setNotebook(c *caller, ask struct {
	From    int64  `json:"p_from"`
	Version int64  `json:"p_version"`
	Sealed  string `json:"p_sealed"`
}) (any, error) {
	if err := c.pay("notebook", 1, 120, 60); err != nil {
		return nil, err
	}
	if len(ask.Sealed) > 600000 {
		return nil, overdone("too_many")
	}
	if !bookText.MatchString(ask.Sealed) || ask.Version <= 0 {
		return nil, wrong("bad_request")
	}
	book := c.books[c.me.ID]
	if ask.From == 0 && book != nil || ask.From != 0 && (book == nil || book.Version != ask.From || ask.Version <= ask.From) {
		return false, nil
	}
	book = &Notebook{ask.Version, ask.Sealed, time.Now()}
	c.books[c.me.ID] = book
	c.dirty["books/"+c.me.ID] = book
	if len(c.me.Contacts) > 0 {
		c.me.Contacts = nil
		c.touchAccount(c.me)
	}
	c.tellUser(c.me.ID, "contacts", none{})
	return true, nil
}

// ------------------------------------------------------------------ сигналы

func (c *caller) paySignal(body json.RawMessage, most int) error {
	if err := c.pay("signal", 1, 1200, 60); err != nil {
		return err
	}
	if len(body) == 0 || string(body) == "null" || len(body) > most {
		return wrong("bad_request")
	}
	if err := c.pay("signal_minute", len(body), 4_000_000, 60); err != nil {
		return err
	}
	return c.pay("signal_day", len(body), 40_000_000, 86400)
}

func signalDevice(c *caller, ask struct {
	From string          `json:"p_from"`
	To   string          `json:"p_to"`
	Body json.RawMessage `json:"p_body"`
}) (any, error) {
	if err := c.own(ask.From); err != nil {
		return nil, err
	}
	if err := c.paySignal(ask.Body, 130_000); err != nil {
		return nil, err
	}
	target := c.accounts[c.devices[ask.To]]
	if target == nil || slices.Contains(target.Blocks, c.me.ID) {
		return false, nil
	}
	c.tellUser(target.ID, "signal", map[string]any{"to": ask.To, "from": c.me.ID, "device": ask.From, "body": ask.Body})
	return true, nil
}

func joinRelays(c *caller, ask struct {
	Device string `json:"p_device"`
	Key    string `json:"p_key"`
}) (any, error) {
	if err := c.own(ask.Device); err != nil {
		return nil, err
	}
	if err := c.pay("relays", 1, 30, 3600); err != nil {
		return nil, err
	}
	if c.keys[ask.Key] != "" || !keyText.MatchString(ask.Key) {
		return nil, wrong("bad_request")
	}
	now := time.Now()
	maps.DeleteFunc(c.helpers, func(_ string, one *helper) bool { return now.Sub(one.seen) > 24*time.Hour })
	mine := c.helpers[ask.Device]
	if mine == nil || mine.key != ask.Key {
		mine = &helper{token: newID(), key: ask.Key}
		c.helpers[ask.Device] = mine
	}
	mine.seen = now
	// Кто закрыл приложение, тот на просьбу не ответит, а места в списке восемь.
	online, others := c.hub.online(), []any{}
	for device, one := range c.helpers {
		if user := c.devices[device]; user != c.me.ID && online[user] {
			others = append(others, map[string]any{"id": one.token, "key": one.key})
		}
	}
	rand.Shuffle(len(others), func(i, j int) { others[i], others[j] = others[j], others[i] })
	return map[string]any{"me": mine.token, "others": others[:min(8, len(others))]}, nil
}

func leaveRelays(c *caller, ask struct {
	Device string `json:"p_device"`
}) (any, error) {
	if err := c.own(ask.Device); err != nil {
		return nil, err
	}
	delete(c.helpers, ask.Device)
	return nil, nil
}

func signalRelay(c *caller, ask struct {
	Device string          `json:"p_device"`
	To     string          `json:"p_to"`
	Body   json.RawMessage `json:"p_body"`
}) (any, error) {
	if err := c.own(ask.Device); err != nil {
		return nil, err
	}
	if err := c.paySignal(ask.Body, 24_000); err != nil {
		return nil, err
	}
	mine := c.helpers[ask.Device]
	if mine == nil {
		return nil, wrong("bad_request")
	}
	for device, one := range c.helpers {
		if target := c.devices[device]; one.token == ask.To && target != "" {
			c.tellUser(target, "relay", map[string]any{"to": ask.To, "from": mine.token, "key": mine.key, "body": ask.Body})
		}
	}
	return true, nil
}

// iceServers назначает медиасервер всей базе: он в той же программе.
func iceServers(c *caller, _ none) (any, error) {
	return c.ice(), nil
}

// ------------------------------------------------------------------ серверы

func myServers(c *caller, _ none) (any, error) {
	type place struct {
		at   time.Time
		hall *Hall
	}
	var mine []place
	for _, hall := range c.halls {
		for _, one := range hall.Members {
			if one.ID == c.me.ID {
				mine = append(mine, place{one.At, hall})
			}
		}
	}
	sort.Slice(mine, func(i, j int) bool { return mine[i].at.Before(mine[j].at) })
	all := []any{}
	for _, one := range mine {
		all = append(all, c.hallView(one.hall))
	}
	return all, nil
}

func (c *caller) hallView(hall *Hall) any {
	rooms := slices.Clone(hall.Channels)
	sort.SliceStable(rooms, func(i, j int) bool {
		if rooms[i].Kind != rooms[j].Kind {
			return rooms[i].Kind < rooms[j].Kind
		}
		return rooms[i].At.Before(rooms[j].At)
	})
	channels := []any{}
	for _, one := range rooms {
		channels = append(channels, map[string]any{"id": one.ID, "name": one.Name, "kind": one.Kind})
	}
	var people []*Account
	for _, one := range hall.Members {
		if person := c.accounts[one.ID]; person != nil {
			people = append(people, person)
		}
	}
	sort.Slice(people, func(i, j int) bool {
		one, two := strings.ToLower(people[i].Name), strings.ToLower(people[j].Name)
		return one < two || one == two && people[i].ID < people[j].ID
	})
	members := []any{}
	for _, one := range people {
		members = append(members, profile(one))
	}
	passes := map[string]string{}
	maps.Copy(passes, hall.Passes)
	return map[string]any{
		"id": hall.ID, "name": hall.Name, "owner": hall.Owner, "invite": hall.Invite, "face": hall.Face,
		"room": hall.Room, "epoch": hall.Epoch, "passes": passes, "channels": channels, "members": members,
	}
}

func (c *caller) freeID(id *string) (string, error) {
	if id == nil {
		return newID(), nil
	}
	if !idText.MatchString(*id) || c.halls[*id] != nil {
		return "", wrong("bad_request")
	}
	for _, hall := range c.halls {
		if slices.ContainsFunc(hall.Channels, func(one Channel) bool { return one.ID == *id }) {
			return "", wrong("bad_request")
		}
	}
	return *id, nil
}

func newInvite() (string, error) { return random(10) }

func createServer(c *caller, ask struct {
	Name     string  `json:"p_name"`
	Server   *string `json:"p_server"`
	Channels []struct {
		ID, Name, Kind string
	} `json:"p_channels"`
}) (any, error) {
	if err := c.pay("servers", 1, 10, 3600); err != nil {
		return nil, err
	}
	owned := 0
	for _, hall := range c.halls {
		if hall.Owner == c.me.ID {
			owned++
		}
	}
	if owned >= 50 {
		return nil, overdone("too_many")
	}
	name := strings.Trim(ask.Name, " ")
	id, err := c.freeID(ask.Server)
	if err != nil || !goodTitle(name) {
		return nil, wrong("bad_request")
	}
	invite, err := newInvite()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	hall := &Hall{ID: id, Name: name, Owner: c.me.ID, Invite: invite, Created: now, Members: []Member{{c.me.ID, now}}, Passes: map[string]string{}}
	if ask.Server != nil {
		hall.Epoch = 1
	}
	if ask.Channels == nil {
		hall.Channels = []Channel{{newID(), "общий", "text", now}, {newID(), "Голосовой", "voice", now}}
	}
	for i, one := range ask.Channels[:min(10, len(ask.Channels))] {
		id, err := c.freeID(&one.ID)
		if err != nil || !goodTitle(one.Name) || one.Kind != "text" && one.Kind != "voice" {
			return nil, wrong("bad_request")
		}
		hall.Channels = append(hall.Channels, Channel{id, one.Name, one.Kind, now.Add(time.Duration(i) * time.Millisecond)})
	}
	c.halls[id] = hall
	c.touchHall(hall)
	c.tellUser(c.me.ID, "servers", none{})
	return id, nil
}

func joinServer(c *caller, ask struct {
	Invite string `json:"p_invite"`
}) (any, error) {
	if err := c.pay("join", 1, 20, 60); err != nil {
		return nil, err
	}
	invite := strings.ToLower(strings.TrimSpace(ask.Invite))
	for _, hall := range c.halls {
		if hall.Invite != invite {
			continue
		}
		if len(hall.Members) >= 100 {
			return nil, overdone("server_full")
		}
		if !member(hall, c.me.ID) {
			hall.Members = append(hall.Members, Member{c.me.ID, time.Now()})
		}
		c.tellUser(c.me.ID, "servers", none{})
		c.changed(hall)
		return hall.ID, nil
	}
	return nil, &Trouble{400, "P0002", "bad_invite"}
}

func (b *Base) leave(hall *Hall, user string) {
	hall.Members = slices.DeleteFunc(hall.Members, func(one Member) bool { return one.ID == user })
	if one := b.accounts[user]; one != nil {
		for _, device := range one.Devices {
			delete(hall.Passes, device.ID)
			hall.Grants = slices.DeleteFunc(hall.Grants, func(g Grant) bool { return g.Device == device.ID })
		}
	}
	b.touchHall(hall)
	id := hall.ID
	b.later(func() { b.hub.expel(user, id) })
}

func leaveServer(c *caller, ask struct {
	Server string `json:"p_server"`
}) (any, error) {
	if err := c.pay("join", 1, 20, 60); err != nil {
		return nil, err
	}
	hall := c.halls[ask.Server]
	if hall == nil || hall.Owner == c.me.ID || !member(hall, c.me.ID) {
		return nil, denied("owner_stays")
	}
	c.leave(hall, c.me.ID)
	c.changed(hall)
	return nil, nil
}

func (b *Base) dropHall(hall *Hall) {
	for _, one := range hall.Members {
		b.tellUser(one.ID, "servers", none{})
	}
	delete(b.halls, hall.ID)
	b.dirty["halls/"+hall.ID] = nil
	id := hall.ID
	b.later(func() { b.hub.expel("", id) })
}

func deleteServer(c *caller, ask struct {
	Server string `json:"p_server"`
}) (any, error) {
	hall, err := c.manage(ask.Server)
	if err == nil {
		c.dropHall(hall)
	}
	return nil, err
}

func rekeyServer(c *caller, ask struct {
	Server   string            `json:"p_server"`
	Device   string            `json:"p_device"`
	Epoch    int               `json:"p_epoch"`
	Name     string            `json:"p_name"`
	Channels map[string]string `json:"p_channels"`
	Grants   []struct {
		Device, Box string
	} `json:"p_grants"`
}) (any, error) {
	hall, err := c.manage(ask.Server)
	if err != nil {
		return nil, err
	}
	if err := c.own(ask.Device); err != nil {
		return nil, err
	}
	if len(ask.Grants) > 1000 {
		return nil, overdone("too_many")
	}
	if hall.Epoch != ask.Epoch-1 {
		return nil, &Trouble{400, "P0001", "stale"}
	}
	bad := !goodTitle(ask.Name)
	for _, name := range ask.Channels {
		bad = bad || !goodTitle(name)
	}
	for _, one := range ask.Grants {
		bad = bad || !fits(one.Box, 2000)
	}
	if bad {
		return nil, wrong("bad_request")
	}
	hall.Epoch, hall.Name = ask.Epoch, ask.Name
	for i := range hall.Channels {
		if name, ok := ask.Channels[hall.Channels[i].ID]; ok {
			hall.Channels[i].Name = name
		}
	}
	hall.Passes = map[string]string{}
	hall.Grants = slices.DeleteFunc(hall.Grants, func(one Grant) bool { return one.Epoch < ask.Epoch-50 })
	for _, one := range ask.Grants {
		if user := c.devices[one.Device]; user != "" && member(hall, user) && !hasGrant(hall, one.Device, ask.Epoch) {
			hall.Grants = append(hall.Grants, Grant{one.Device, ask.Epoch, ask.Device, one.Box})
		}
	}
	c.changed(hall)
	return nil, nil
}

func hasGrant(hall *Hall, device string, epoch int) bool {
	return slices.ContainsFunc(hall.Grants, func(one Grant) bool { return one.Device == device && one.Epoch == epoch })
}

func grantServer(c *caller, ask struct {
	Server string `json:"p_server"`
	From   string `json:"p_from"`
	To     string `json:"p_to"`
	Epoch  int    `json:"p_epoch"`
	Box    string `json:"p_box"`
}) (any, error) {
	if err := c.pay("grant", 1, 300, 60); err != nil {
		return nil, err
	}
	if err := c.own(ask.From); err != nil {
		return nil, err
	}
	if err := c.own(ask.To); err != nil {
		return nil, err
	}
	if !fits(ask.Box, 2000) {
		return nil, wrong("bad_request")
	}
	hall := c.halls[ask.Server]
	if hall == nil || hall.Epoch != ask.Epoch || !member(hall, c.me.ID) {
		return nil, nil
	}
	hall.Grants = slices.DeleteFunc(hall.Grants, func(one Grant) bool { return one.Device == ask.To && one.Epoch == ask.Epoch })
	hall.Grants = append(hall.Grants, Grant{ask.To, ask.Epoch, ask.From, ask.Box})
	c.touchHall(hall)
	c.tellUser(c.me.ID, "servers", none{})
	return nil, nil
}

func myGrants(c *caller, ask struct {
	Device string `json:"p_device"`
}) (any, error) {
	if err := c.pay("grant", 1, 300, 60); err != nil {
		return nil, err
	}
	if err := c.own(ask.Device); err != nil {
		return nil, err
	}
	type found struct {
		Server string `json:"server"`
		Epoch  int    `json:"epoch"`
		Box    string `json:"box"`
		Device string `json:"device"`
		User   string `json:"user"`
	}
	all := []found{}
	for _, hall := range c.halls {
		if !member(hall, c.me.ID) {
			continue
		}
		for _, one := range hall.Grants {
			if user := c.devices[one.From]; one.Device == ask.Device && user != "" {
				all = append(all, found{hall.ID, one.Epoch, one.Box, one.From, user})
			}
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Epoch < all[j].Epoch })
	return all, nil
}

func showPass(c *caller, ask struct {
	Server string `json:"p_server"`
	Device string `json:"p_device"`
	Epoch  int    `json:"p_epoch"`
	Pass   string `json:"p_pass"`
}) (any, error) {
	if err := c.pay("grant", 1, 300, 60); err != nil {
		return nil, err
	}
	if err := c.own(ask.Device); err != nil {
		return nil, err
	}
	if !passText.MatchString(ask.Pass) {
		return nil, wrong("bad_request")
	}
	hall := c.halls[ask.Server]
	if hall == nil || hall.Epoch != ask.Epoch || !member(hall, c.me.ID) {
		return nil, nil
	}
	hall.Passes[ask.Device] = ask.Pass
	hall.Grants = slices.DeleteFunc(hall.Grants, func(one Grant) bool { return one.Device == ask.Device && one.Epoch <= ask.Epoch })
	c.changed(hall)
	return nil, nil
}

func renameServer(c *caller, ask struct {
	Server string `json:"p_server"`
	Name   string `json:"p_name"`
}) (any, error) {
	hall, err := c.manage(ask.Server)
	if err != nil {
		return nil, err
	}
	name := strings.Trim(ask.Name, " ")
	if !goodTitle(name) {
		return nil, wrong("bad_request")
	}
	hall.Name = name
	c.changed(hall)
	return nil, nil
}

func setServerFace(c *caller, ask struct {
	Server string  `json:"p_server"`
	Face   *string `json:"p_face"`
}) (any, error) {
	hall, err := c.manage(ask.Server)
	if err != nil {
		return nil, err
	}
	if ask.Face != nil && !faceText.MatchString(*ask.Face) {
		return nil, wrong("bad_request")
	}
	hall.Face = ask.Face
	c.changed(hall)
	return nil, nil
}

func renewInvite(c *caller, ask struct {
	Server string `json:"p_server"`
}) (any, error) {
	hall, err := c.manage(ask.Server)
	if err != nil {
		return nil, err
	}
	invite, err := newInvite()
	if err != nil {
		return nil, err
	}
	hall.Invite = invite
	c.changed(hall)
	return invite, nil
}

func kickMember(c *caller, ask struct {
	Server string `json:"p_server"`
	User   string `json:"p_user"`
}) (any, error) {
	hall, err := c.manage(ask.Server)
	if err != nil {
		return nil, err
	}
	if ask.User == c.me.ID {
		return nil, denied("owner_stays")
	}
	invite, err := newInvite()
	if err != nil {
		return nil, err
	}
	c.leave(hall, ask.User)
	c.tellUser(ask.User, "servers", none{})
	// Участники услышат об этом на прежнем канале и перейдут на новый: он виден только им.
	c.tellHall(hall)
	room := newID()
	hall.Invite, hall.Room = invite, &room
	return nil, nil
}

func createChannel(c *caller, ask struct {
	Server  string  `json:"p_server"`
	Name    string  `json:"p_name"`
	Kind    string  `json:"p_kind"`
	Channel *string `json:"p_channel"`
}) (any, error) {
	hall, err := c.manage(ask.Server)
	if err != nil {
		return nil, err
	}
	if len(hall.Channels) >= 100 {
		return nil, overdone("too_many")
	}
	name := strings.Trim(ask.Name, " ")
	id, err := c.freeID(ask.Channel)
	if err != nil || !goodTitle(name) || ask.Kind != "text" && ask.Kind != "voice" {
		return nil, wrong("bad_request")
	}
	hall.Channels = append(hall.Channels, Channel{id, name, ask.Kind, time.Now()})
	c.changed(hall)
	return id, nil
}

func (c *caller) manageChannel(id string) (*Hall, int, error) {
	if err := c.pay("manage", 1, 120, 60); err != nil {
		return nil, 0, err
	}
	for _, hall := range c.halls {
		if hall.Owner != c.me.ID {
			continue
		}
		if at := slices.IndexFunc(hall.Channels, func(one Channel) bool { return one.ID == id }); at >= 0 {
			return hall, at, nil
		}
	}
	return nil, 0, denied("owner_only")
}

func renameChannel(c *caller, ask struct {
	Channel string `json:"p_channel"`
	Name    string `json:"p_name"`
}) (any, error) {
	hall, at, err := c.manageChannel(ask.Channel)
	if err != nil {
		return nil, err
	}
	name := strings.Trim(ask.Name, " ")
	if !goodTitle(name) {
		return nil, wrong("bad_request")
	}
	hall.Channels[at].Name = name
	c.changed(hall)
	return nil, nil
}

func deleteChannel(c *caller, ask struct {
	Channel string `json:"p_channel"`
}) (any, error) {
	hall, at, err := c.manageChannel(ask.Channel)
	if err != nil {
		return nil, err
	}
	hall.Channels = slices.Delete(hall.Channels, at, at+1)
	c.changed(hall)
	return nil, nil
}
