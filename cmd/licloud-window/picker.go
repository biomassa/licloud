package main

import (
	"path/filepath"
	"slices"
	"strings"

	"codeberg.org/puregotk/puregotk/v4/adw"
	"codeberg.org/puregotk/puregotk/v4/gtk"

	"github.com/biomassa/licloud/internal/config"
	"github.com/biomassa/licloud/internal/daemon"
	"github.com/biomassa/licloud/internal/ipc"
)

// node is one folder in the tree.
type node struct {
	daemon.Entry
	path   string
	depth  int
	up     *node
	kids   []*node
	loaded bool
	open   bool
	cover  bool // inside a selected folder
	synced bool // already a synced folder, or inside one

	row   *gtk.ListBoxRow
	check *gtk.CheckButton
	arrow *gtk.Button
}

type picker struct {
	u      *ui
	list   *gtk.ListBox
	top    []*node
	busy   bool // changing the ticks ourselves
	change func()
}

func (p *picker) load(parent *node, done func()) {
	id := ""
	if parent != nil {
		id = parent.ID
	}
	var got []daemon.Entry
	p.u.call("browse", ipc.Args{ID: id}, &got, func(err error) {
		if err != nil {
			p.u.toast(err.Error())
			return
		}
		var kids []*node
		for _, e := range got {
			if e.App {
				continue // folders that belong to apps are not offered
			}
			n := &node{Entry: e, path: e.Name, up: parent}
			if parent != nil {
				n.path, n.depth = parent.path+"/"+e.Name, parent.depth+1
			}
			for _, f := range p.u.st.Folders {
				n.synced = n.synced || f.Path == n.path || strings.HasPrefix(n.path, f.Path+"/")
			}
			kids = append(kids, n)
		}
		at := int32(0)
		if parent != nil {
			parent.kids, parent.loaded = kids, true
			at = parent.row.GetIndex() + 1
			if len(kids) == 0 {
				parent.arrow.SetVisible(false)
			}
		} else {
			p.top = kids
		}
		for i, n := range kids {
			p.build(n)
			p.list.Insert(&n.row.Widget, at+int32(i))
		}
		p.refresh()
		if done != nil {
			done()
		}
	})
}

func (p *picker) build(n *node) {
	n.check = gtk.NewCheckButton()
	n.check.SetValign(gtk.AlignCenterValue)
	toggled := func(gtk.CheckButton) {
		if !p.busy {
			p.tick(n, n.check.GetActive())
		}
	}
	n.check.ConnectToggled(&toggled)
	n.arrow = gtk.NewButtonFromIconName("pan-end-symbolic")
	n.arrow.AddCssClass("flat")
	n.arrow.SetTooltipText("Show the folders inside")
	expand := func(gtk.Button) { p.expand(n) }
	n.arrow.ConnectClicked(&expand)
	name := ellipsis(label(n.Name))
	name.SetHexpand(true)
	b := hbox(8, &n.arrow.Widget, &n.check.Widget, &icon("folder-symbolic").Widget, &name.Widget, &label(size(n.Size), "dim-label").Widget)
	b.SetMarginStart(int32(6 + 26*n.depth))
	b.SetMarginEnd(12)
	b.SetMarginTop(4)
	b.SetMarginBottom(4)
	n.row = gtk.NewListBoxRow()
	n.row.SetActivatable(false)
	n.row.SetChild(&b.Widget)
}

func (p *picker) expand(n *node) {
	n.open = !n.open
	name := "pan-end-symbolic"
	if n.open {
		name = "pan-down-symbolic"
	}
	n.arrow.SetIconName(name)
	if n.open && !n.loaded {
		p.load(n, nil)
		return
	}
	p.refresh()
}

// tick selects a folder with everything in it, or clears it. A selected folder
// replaces selections inside it.
func (p *picker) tick(n *node, on bool) {
	var clear func(*node)
	clear = func(x *node) {
		for _, k := range x.kids {
			p.set(k, false)
			clear(k)
		}
	}
	clear(n)
	p.set(n, on)
	p.refresh()
}

func (p *picker) set(n *node, on bool) {
	p.busy = true
	n.check.SetActive(on)
	p.busy = false
}

// refresh shows inherited and partial ticks, and hides folded rows.
func (p *picker) refresh() {
	var walk func(n *node, shown, covered bool) (inside bool)
	walk = func(n *node, shown, covered bool) bool {
		n.row.SetVisible(shown)
		on := !covered && n.check.GetActive() && !n.synced
		if covered || n.synced {
			p.set(n, true)
		}
		n.check.SetSensitive(!covered && !n.synced)
		inside := false
		for _, k := range n.kids {
			if !covered && !on && !n.synced && !k.synced && k.cover {
				p.set(k, false) // its parent was just cleared
				k.cover = false
			}
			if covered || on {
				k.cover = true
			}
			inside = walk(k, shown && n.open, covered || on) || inside
		}
		n.check.SetInconsistent(inside && !on && !covered && !n.synced)
		return inside || on || n.synced
	}
	for _, n := range p.top {
		walk(n, true, false)
	}
	if p.change != nil {
		p.change()
	}
}

// chosen returns the selected folders, never one inside another.
func (p *picker) chosen() []*node {
	var out []*node
	var walk func([]*node)
	walk = func(ns []*node) {
		for _, n := range ns {
			if n.synced {
				continue
			}
			if n.check.GetActive() {
				out = append(out, n)
			} else {
				walk(n.kids)
			}
		}
	}
	walk(p.top)
	return out
}

// addView is the folder tree followed by the places on this computer.
func (u *ui) addView(first bool, done func()) *gtk.Widget {
	steps := gtk.NewStack()
	steps.SetTransitionType(gtk.StackTransitionTypeSlideLeftValue)

	p := &picker{u: u, list: gtk.NewListBox()}
	p.list.AddCssClass("boxed-list")
	p.list.SetSelectionMode(gtk.SelectionNoneValue)
	wait := label("Loading your iCloud folders…", "dim-label")
	head := group("Choose folders", "")
	next := button("Continue", func() {
		var places *gtk.Widget
		places = u.placeView(p.chosen(), first, func() {
			steps.SetVisibleChildName("tree")
			steps.Remove(places)
		}, done)
		steps.AddNamed(places, "places")
		steps.SetVisibleChildName("places")
	}, "suggested-action", "pill")
	next.SetHalign(gtk.AlignCenterValue)
	next.SetSensitive(false)
	p.change = func() { next.SetSensitive(len(p.chosen()) > 0) }
	p.load(nil, func() {
		wait.SetVisible(false)
		if len(p.top) == 0 {
			wait.SetText("There are no folders in your iCloud Drive.")
			wait.SetVisible(true)
		}
	})
	steps.AddNamed(page(&head.Widget, &wait.Widget, &p.list.Widget, &next.Widget), "tree")
	return &steps.Widget
}

// placeView shows where each chosen folder will be kept.
func (u *ui) placeView(ns []*node, first bool, back, done func()) *gtk.Widget {
	base := u.st.Base
	custom := map[*node]string{}
	place := func(n *node) string {
		if c := custom[n]; c != "" {
			return c
		}
		return filepath.Join(base, filepath.FromSlash(n.path))
	}
	g := group("Where to keep them", "")
	rows := map[*node]*adw.ActionRow{}
	update := func() {
		for n, r := range rows {
			r.SetSubtitle(short(place(n)))
		}
	}
	if first {
		r := row("Base folder", short(base))
		r.AddSuffix(&button("Choose…", func() {
			u.chooseFolder("Base folder", base, func(path string) {
				base = path
				r.SetSubtitle(short(base))
				update()
			})
		}).Widget)
		g.Add(&r.Widget)
	}
	for _, n := range ns {
		r := row(n.path, "")
		rows[n] = r
		r.AddPrefix(&icon("folder-symbolic").Widget)
		r.AddSuffix(&button("Choose…", func() {
			u.chooseFolder(n.Name, filepath.Dir(place(n)), func(path string) {
				custom[n] = into(path, n.Name)
				update()
			})
		}).Widget)
		g.Add(&r.Widget)
	}
	update()
	bad := label("", "error")
	bad.SetVisible(false)
	var start *gtk.Button
	todo := slices.Clone(ns)
	fail := func(err error) {
		bad.SetText(err.Error())
		bad.SetVisible(true)
		start.SetSensitive(true)
	}
	var add func()
	add = func() {
		if len(todo) == 0 {
			done()
			return
		}
		n := todo[0]
		f := config.Folder{RemoteID: n.ID, ParentID: n.Parent, Path: n.path, Local: place(n)}
		u.call("add", ipc.Args{Folder: f}, nil, func(err error) {
			if err != nil {
				fail(err)
				return
			}
			todo = todo[1:]
			add()
		})
	}
	start = button("Start syncing", func() {
		bad.SetVisible(false)
		start.SetSensitive(false)
		if first && base != u.st.Base {
			u.call("base", ipc.Args{Path: base}, nil, func(err error) {
				if err != nil {
					fail(err)
					return
				}
				add()
			})
			return
		}
		add()
	}, "suggested-action", "pill")
	start.SetHalign(gtk.AlignCenterValue)
	ret := button("Back", back, "flat")
	ret.SetHalign(gtk.AlignCenterValue)
	return page(&g.Widget, &bad.Widget, &vbox(12, &start.Widget, &ret.Widget).Widget)
}
