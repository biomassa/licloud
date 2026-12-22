package main

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"codeberg.org/puregotk/puregotk/v4/adw"
	"codeberg.org/puregotk/puregotk/v4/gio"
	"codeberg.org/puregotk/puregotk/v4/glib"
	"codeberg.org/puregotk/puregotk/v4/gobject"
	"codeberg.org/puregotk/puregotk/v4/gtk"

	"github.com/biomassa/licloud/internal/activity"
	"github.com/biomassa/licloud/internal/daemon"
	"github.com/biomassa/licloud/internal/engine"
	"github.com/biomassa/licloud/internal/ipc"
	"github.com/biomassa/licloud/internal/state"
)

var pageNames = []string{"folders", "activity", "settings", "account"}

type folderRow struct {
	row  *adw.ActionRow
	icon *gtk.Image
	text string
}

type mainView struct {
	u      *ui
	widget *gtk.Widget
	list   *gtk.ListBox
	rows   []*gtk.ListBoxRow
	stack  *gtk.Stack
	title  *adw.NavigationPage

	questions *gtk.Box // banners
	folders   *adw.PreferencesGroup
	byID      map[string]*folderRow
	order     string // ids shown, to notice a change
	asked     string // questions shown
	problems  *gtk.Box
	problemOf string

	activity *gtk.Box
	newest   int64
	lines    []activity.Line
	shown    int // how many of the lines are on the page

	base     *adw.ActionRow
	account  *gtk.Box
	accountS string
}

func newMain(u *ui) *mainView {
	m := &mainView{u: u, byID: map[string]*folderRow{}}
	m.stack = gtk.NewStack()
	m.stack.AddNamed(m.foldersPage(), "folders")
	m.activity, m.shown = vbox(0), pageLines
	m.stack.AddNamed(page(&m.activity.Widget), "activity")
	m.stack.AddNamed(m.settingsPage(), "settings")
	m.account = vbox(18)
	m.stack.AddNamed(page(&m.account.Widget), "account")

	m.list = gtk.NewListBox()
	m.list.AddCssClass("navigation-sidebar")
	for i, t := range []string{"Folders", "Activity", "Settings", "Account"} {
		b := hbox(12, &icon([]string{"folder-symbolic", "document-open-recent-symbolic", "emblem-system-symbolic", "avatar-default-symbolic"}[i]).Widget, &label(t).Widget)
		r := gtk.NewListBoxRow()
		r.SetChild(&b.Widget)
		m.list.Append(&r.Widget)
		m.rows = append(m.rows, r)
	}
	content := adw.NewToolbarView()
	ch := adw.NewHeaderBar()
	content.AddTopBar(&ch.Widget)
	content.SetContent(&m.stack.Widget)
	m.title = adw.NewNavigationPage(&content.Widget, "Folders")
	side := adw.NewToolbarView()
	sh := adw.NewHeaderBar()
	side.AddTopBar(&sh.Widget)
	side.SetContent(&m.list.Widget)
	split := adw.NewNavigationSplitView()
	split.SetMinSidebarWidth(160)
	split.SetMaxSidebarWidth(190)
	split.SetSidebar(adw.NewNavigationPage(&side.Widget, "licloud"))
	split.SetContent(m.title)

	picked := func(_ gtk.ListBox, row uintptr) {
		if row == 0 {
			return
		}
		r := gtk.ListBoxRowNewFromInternalPtr(row)
		i := int(r.GetIndex())
		m.stack.SetVisibleChildName(pageNames[i])
		m.title.SetTitle([]string{"Folders", "Activity", "Settings", "Account"}[i])
		if i == 1 {
			m.loadActivity()
		}
	}
	m.list.ConnectRowSelected(&picked)
	m.list.SelectRow(m.rows[0])
	m.widget = &split.Widget
	return m
}

func (m *mainView) show(name string) {
	for i, n := range pageNames {
		if n == name {
			m.list.SelectRow(m.rows[i])
		}
	}
}

// apply shows a new status. Rows are changed in place; widgets are rebuilt only
// when the set of folders or questions changes.
func (m *mainView) apply() {
	s := m.u.st
	ids := ""
	for _, f := range s.Folders {
		ids += f.ID + "\x00" + f.Local + "\x00"
	}
	if ids != m.order {
		for _, r := range m.byID {
			m.folders.Remove(&r.row.Widget)
		}
		clear(m.byID)
		for _, f := range s.Folders {
			m.addRow(f)
		}
		m.order = ids
	}
	for _, f := range s.Folders {
		m.fill(m.byID[f.ID], f)
	}
	m.applyQuestions(s)
	m.applyProblems(s)
	m.base.SetSubtitle(short(s.Base))
	m.applyAccount(s)
	if s.Mode != daemon.Syncing {
		m.loadActivity()
	}
}

// ── folders ─────────────────────────────────────────────────────────────────

func (m *mainView) foldersPage() *gtk.Widget {
	m.questions = vbox(12)
	m.problems = vbox(0)
	m.folders = group("", "")
	add := button("Add folder", func() {
		if m.u.st.Mode == daemon.SignedOut {
			m.show("account")
			return
		}
		var d *adw.Dialog
		d = m.u.sheet("Add folder", m.u.addView(false, func() { d.ForceClose() }))
	}, "pill")
	add.SetHalign(gtk.AlignCenterValue)
	return page(&m.questions.Widget, &m.folders.Widget, &add.Widget, &m.problems.Widget)
}

func (m *mainView) addRow(f daemon.FolderStatus) {
	id := f.ID
	r := &folderRow{row: row(f.Path, ""), icon: icon("object-select-symbolic")}
	r.row.AddPrefix(&r.icon.Widget)
	menu := gtk.NewPopover()
	items := vbox(0)
	menu.SetChild(&items.Widget)
	menu.AddCssClass("menu")
	more := gtk.NewMenuButton()
	more.SetIconName("view-more-symbolic")
	more.SetValign(gtk.AlignCenterValue)
	more.AddCssClass("flat")
	more.SetPopover(menu)
	r.row.AddSuffix(&more.Widget)
	flat := func(text string, fn func()) {
		b := button("", func() { menu.Popdown(); fn() }, "flat")
		b.SetChild(&label(text).Widget)
		items.Append(&b.Widget)
	}
	flat("Open", func() {
		gtk.ShowUri(&m.u.win.Window, "file://"+(&gioPath{f.Local}).escaped(), 0)
	})
	flat("Move…", func() {
		m.u.chooseFolder("Move "+path.Base(f.Path)+" to", filepath.Dir(f.Local), func(dir string) {
			to := into(dir, filepath.Base(f.Local))
			m.u.call("move", ipc.Args{ID: id, Path: to}, nil, func(err error) {
				if err != nil {
					m.u.toast(err.Error())
				} else {
					m.u.toast("Moved to " + short(to))
				}
			})
		})
	})
	flat("Stop syncing", func() {
		m.u.ask("Stop syncing "+f.Path+"?", "The files stay here and on iCloud.", func(string) {
			m.u.call("remove", ipc.Args{ID: id}, nil, nil)
		}, [3]string{"cancel", "Cancel"}, [3]string{"stop", "Stop syncing", "suggested"})
	})
	m.byID[id] = r
	m.folders.Add(&r.row.Widget)
}

func (m *mainView) fill(r *folderRow, f daemon.FolderStatus) {
	text, name := short(f.Local), "object-select-symbolic"
	switch {
	case m.u.st.Mode == daemon.SignedOut:
		name, text = "network-offline-symbolic", "Signed out"
	case m.u.st.Paused:
		name, text = "media-playback-pause-symbolic", "Paused"
	case f.Mode == daemon.Question:
		name, text = "dialog-question-symbolic", "Needs your answer"
	case f.Mode == daemon.Offline:
		name, text = "network-offline-symbolic", "Offline"
	case f.Mode == daemon.Problem:
		name, text = "dialog-warning-symbolic", f.Error
		if text == "" {
			text = plural(len(f.Failed), "file did not sync", "files did not sync")
		}
	case f.Mode == daemon.Syncing && f.Total > 0:
		name, text = "emblem-synchronizing-symbolic", fmt.Sprintf("Syncing %d of %d", min(f.Done+1, f.Total), f.Total)
	case f.Checked == 0:
		name, text = "emblem-synchronizing-symbolic", "Syncing"
	}
	if r.text != name+text {
		r.text = name + text
		r.icon.SetFromIconName(name)
		r.row.SetSubtitle(text)
	}
}

func empty(b *gtk.Box) {
	for w := b.GetFirstChild(); w != nil; w = b.GetFirstChild() {
		b.Remove(w)
	}
}

func (m *mainView) banner(title, text string, buttons ...*gtk.Button) {
	h := hbox(8)
	for _, b := range buttons {
		h.Append(&b.Widget)
	}
	b := vbox(6, &label(title, "heading").Widget, &label(text).Widget, &h.Widget)
	b.SetMarginTop(12)
	b.SetMarginBottom(12)
	b.SetMarginStart(12)
	b.SetMarginEnd(12)
	c := vbox(0, &b.Widget)
	c.AddCssClass("card")
	m.questions.Append(&c.Widget)
}

func (m *mainView) applyQuestions(s daemon.Status) {
	key := fmt.Sprint(s.Mode == daemon.SignedOut)
	for _, f := range s.Folders {
		key += fmt.Sprint(f.ID, len(f.Deletions), f.Large)
		if len(f.Deletions) > 0 {
			key += f.Deletions[0].Key
		}
	}
	if key == m.asked {
		return
	}
	m.asked = key
	empty(m.questions)
	if s.Mode == daemon.SignedOut {
		m.banner("Sign in to iCloud again", "Syncing waits until you sign in.",
			button("Sign in", func() { m.show("account") }, "suggested-action"))
	}
	for _, f := range s.Folders {
		id := f.ID
		if n := len(f.Deletions); n > 0 {
			where, there := "on iCloud", "Delete here too"
			if f.Deletions[0].From == engine.Here {
				where, there = "on this computer", "Delete on iCloud too"
			}
			title := fmt.Sprintf("%d files were deleted %s", n, where)
			if n == 1 {
				title = "1 file was deleted " + where
			}
			keys := make([]string, n)
			for i, d := range f.Deletions {
				keys[i] = d.Key
			}
			m.banner(title, f.Path+". Nothing else is deleted until you answer.",
				button(there, func() { m.u.call("deletions", ipc.Args{ID: id, Yes: true}, nil, nil) }, "destructive-action"),
				button("Keep and restore", func() { m.u.call("deletions", ipc.Args{ID: id}, nil, nil) }),
				button("Show files", func() { m.u.sheet("Deleted files", filesList(keys)) }))
		}
		for _, l := range f.Large {
			key := l.Key
			m.banner(fmt.Sprintf("Sync %s (%s)?", path.Base(key), size(l.Size)), f.Path+"/"+key,
				button("Sync", func() { m.u.call("large", ipc.Args{ID: id, Key: key, Yes: true}, nil, nil) }, "suggested-action"),
				button("Skip", func() { m.u.call("large", ipc.Args{ID: id, Key: key}, nil, nil) }))
		}
	}
}

const mostRows = 200 // a longer list helps no one and costs memory

func filesList(keys []string) *gtk.Widget {
	g := group("", "")
	for i, k := range keys {
		if i == mostRows {
			g.Add(&row(fmt.Sprintf("and %d more", len(keys)-i), "").Widget)
			break
		}
		g.Add(&row(path.Base(k), dirOf(k)).Widget)
	}
	return page(&g.Widget)
}

func dirOf(k string) string {
	if d := path.Dir(k); d != "." {
		return d
	}
	return ""
}

// applyProblems lists what is not synced, and why.
func (m *mainView) applyProblems(s daemon.Status) {
	type line struct{ name, why string }
	var lines []line
	for _, f := range s.Folders {
		for _, x := range f.Failed {
			lines = append(lines, line{f.Path + "/" + x.Path, x.Error})
		}
		for _, k := range f.Unsupported {
			lines = append(lines, line{f.Path + "/" + k, "a Mac document bundle, which cannot be synced safely"})
		}
		for _, x := range f.Refused {
			lines = append(lines, line{f.Path + "/" + x.Key, x.Reason})
		}
	}
	if key := fmt.Sprint(lines); key != m.problemOf {
		m.problemOf = key
		empty(m.problems)
		if len(lines) == 0 {
			return
		}
		g := group("Not synced", "")
		for i, l := range lines {
			if i == mostRows {
				g.Add(&row(fmt.Sprintf("and %d more", len(lines)-i), "").Widget)
				break
			}
			g.Add(&row(l.name, l.why).Widget)
		}
		m.problems.Append(&g.Widget)
	}
}

// ── activity ────────────────────────────────────────────────────────────────

// How many lines the page shows at first, and adds with Show more.
const pageLines = 200

// What happened to a file, its icon and the icon's colour.
var did = map[string][3]string{
	string(engine.Upload):      {"Uploaded", "licloud-upload-symbolic", "uploaded"},
	string(engine.Download):    {"Downloaded", "licloud-download-symbolic", "downloaded"},
	string(engine.Conflict):    {"Kept both versions", "edit-copy-symbolic"},
	string(engine.TrashLocal):  {"Moved to the trash here", "user-trash-symbolic"},
	string(engine.TrashRemote): {"Moved to the trash on iCloud", "user-trash-symbolic"},
	string(engine.RenameLocal): {"Renamed here", "document-edit-symbolic"},
	string(engine.MoveRemote):  {"Renamed on iCloud", "document-edit-symbolic"},
}

func (m *mainView) loadActivity() {
	var ev []state.Event
	m.u.call("recent", ipc.Args{}, &ev, func(err error) {
		if err != nil {
			return
		}
		newest := int64(1)
		if len(ev) > 0 {
			newest = ev[0].At + int64(len(ev))
		}
		if newest == m.newest {
			return
		}
		m.newest = newest
		names, ardia := map[string]string{}, map[string]bool{}
		for _, f := range m.u.st.Folders {
			names[f.ID], ardia[f.ID] = f.Path, f.IsArdia()
		}
		m.lines = activity.Lines(ev, ardia)
		m.showActivity(names)
	})
}

// showActivity fills the page with the newest lines, up to m.shown.
func (m *mainView) showActivity(names map[string]string) {
	empty(m.activity)
	if len(m.lines) == 0 {
		m.activity.Append(&label("Synced files appear here.", "dim-label").Widget)
		return
	}
	var g *adw.PreferencesGroup
	day := ""
	add := func(l activity.Line) {
		at := time.UnixMilli(l.At)
		if d := dayName(at, time.Now()); d != day {
			day = d
			g = group(d, "")
			if m.activity.GetFirstChild() != nil {
				g.SetMarginTop(18)
			}
			m.activity.Append(&g.Widget)
		}
		what := did[l.Kind]
		title, text := path.Base(l.Key), what[0]+" · "+names[l.Pair]+"/"+strings.TrimSuffix(l.Key, path.Base(l.Key))
		if l.Up+l.Down > 0 {
			title, text = names[l.Pair], counts(l.Up, l.Down)
		}
		r := row(title, text)
		i := &icon(what[1], strings.Fields(what[2])...).Widget
		if l.Up > 0 && l.Down > 0 {
			up, down := did[string(engine.Upload)], did[string(engine.Download)]
			i = &hbox(0, &icon(up[1], up[2]).Widget, &icon(down[1], down[2]).Widget).Widget
		}
		i.AddCssClass("did")
		r.AddPrefix(i)
		r.AddSuffix(&label(at.Format("15:04"), "dim-label").Widget)
		g.Add(&r.Widget)
	}
	// Rows are added below the ones already there, so that Show more leaves
	// the page where it is.
	done := 0
	var more *gtk.Button
	fill := func() {
		for ; done < min(m.shown, len(m.lines)); done++ {
			add(m.lines[done])
		}
		if done < len(m.lines) {
			m.activity.Append(&more.Widget)
		}
	}
	more = button("Show more", func() {
		m.shown += pageLines
		m.u.win.SetFocus(nil) // or the focus would move to the top, and the page with it
		more.Ref()
		m.activity.Remove(&more.Widget)
		fill()
		more.Unref()
	})
	more.SetHalign(gtk.AlignCenterValue)
	more.SetMarginTop(18)
	fill()
}

func counts(up, down int) string {
	var s []string
	if up > 0 {
		s = append(s, fmt.Sprintf("%d uploaded", up))
	}
	if down > 0 {
		s = append(s, fmt.Sprintf("%d downloaded", down))
	}
	return strings.Join(s, " · ")
}

func dayName(t, now time.Time) string {
	switch t.Format(time.DateOnly) {
	case now.Format(time.DateOnly):
		return "Today"
	case now.AddDate(0, 0, -1).Format(time.DateOnly):
		return "Yesterday"
	}
	return t.Format("2 January")
}

// ── settings ────────────────────────────────────────────────────────────────

func (m *mainView) settingsPage() *gtk.Widget {
	u := m.u
	g := group("", "")
	m.base = row("Base folder", short(u.st.Base))
	m.base.AddSuffix(&button("Choose…", func() { u.chooseFolder("Base folder", u.st.Base, m.setBase) }).Widget)
	g.Add(&m.base.Widget)

	login := adw.NewSwitchRow()
	login.SetTitle("Start at login")
	known := false
	u.call("autostart", ipc.Args{}, &known, func(err error) {
		login.SetActive(known)
		changed := func(gobject.Object, uintptr) { // any property of the row
			if on := login.GetActive(); on != known {
				known = on
				u.call("set-autostart", ipc.Args{Yes: on}, nil, func(err error) {
					if err != nil {
						known = !on
						login.SetActive(!on)
						u.toast(err.Error())
					}
				})
			}
		}
		login.ConnectNotify(&changed)
	})
	g.Add(&login.Widget)

	l := u.st.Limits
	spin := func(g *adw.PreferencesGroup, title, unit string, lo, hi, step, v float64) *adw.SpinRow {
		r := adw.NewSpinRowWithRange(lo, hi, step)
		r.SetTitle(title)
		r.SetSubtitle(unit)
		r.SetValue(v)
		g.Add(&r.Widget)
		return r
	}
	g2 := group("Checking iCloud", "")
	every := spin(g2, "Check every", "Minutes", 1, 60, 1, float64(l.CheckSeconds)/60)
	ardia := spin(g2, "Check the Ardia folder every", "Seconds, while Ardia is running", 15, 600, 5, float64(l.ArdiaSeconds))
	g3 := group("Ask first", "")
	del := spin(g3, "Deleting more files than", "Files in one check", 1, 1000, 1, float64(l.AskDeletions))
	big := spin(g3, "Syncing files larger than", "MB", 10, 100000, 50, float64(l.AskLargeBytes>>20))

	// Save once the numbers stop changing.
	last := l
	pending := uint32(0)
	var save glib.SourceFunc = func(uintptr) bool {
		pending = 0
		next := daemon.Limits{CheckSeconds: int(every.GetValue()) * 60, ArdiaSeconds: int(ardia.GetValue()),
			AskDeletions: int(del.GetValue()), AskLargeBytes: int64(big.GetValue()) << 20}
		if next != last {
			last = next
			u.call("limits", ipc.Args{Limits: next}, nil, nil)
		}
		return false
	}
	changed := func(gtk.Adjustment) {
		if pending != 0 {
			glib.SourceRemove(pending)
		}
		pending = glib.TimeoutAdd(600, &save, 0)
	}
	for _, r := range []*adw.SpinRow{every, ardia, del, big} {
		r.GetAdjustment().ConnectValueChanged(&changed)
	}
	return page(&g.Widget, &g2.Widget, &g3.Widget)
}

func (m *mainView) setBase(dir string) {
	u := m.u
	if dir == u.st.Base {
		return
	}
	n := 0
	for _, f := range u.st.Folders {
		if strings.HasPrefix(f.Local, u.st.Base+"/") {
			n++
		}
	}
	set := func(move bool) {
		u.call("base", ipc.Args{Path: dir, Yes: move}, nil, func(err error) {
			if err != nil {
				u.toast(err.Error())
			}
		})
	}
	if n == 0 {
		set(false)
		return
	}
	u.ask("Move the folders that already sync?", fmt.Sprintf("%s in %s.", map[bool]string{true: "1 folder is", false: fmt.Sprintf("%d folders are", n)}[n == 1], short(u.st.Base)),
		func(id string) { set(id == "move") },
		[3]string{"cancel", "Cancel"}, [3]string{"leave", "Leave them"}, [3]string{"move", "Move them", "suggested"})
}

// ── account ─────────────────────────────────────────────────────────────────

func (m *mainView) applyAccount(s daemon.Status) {
	key := fmt.Sprint(s.AppleID, s.Mode == daemon.SignedOut)
	if key == m.accountS {
		return
	}
	m.accountS = key
	empty(m.account)
	if s.Mode == daemon.SignedOut {
		m.account.Append(m.u.signInView(s.AppleID, func() { m.show("folders") }))
		return
	}
	g := group("", "")
	r := row("Apple ID", s.AppleID)
	r.AddSuffix(&button("Sign out", func() {
		m.u.ask("Sign out of iCloud?", "Syncing stops. The files stay here and on iCloud.", func(string) {
			m.u.call("signout", ipc.Args{}, nil, nil)
		}, [3]string{"cancel", "Cancel"}, [3]string{"out", "Sign out", "suggested"})
	}).Widget)
	g.Add(&r.Widget)
	m.account.Append(&g.Widget)
}

type gioPath struct{ p string }

func (g *gioPath) escaped() string {
	return strings.TrimPrefix(gio.FileNewForPath(g.p).GetUri(), "file://")
}
