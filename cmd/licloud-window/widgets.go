package main

import (
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"

	"codeberg.org/puregotk/puregotk/v4/adw"
	"codeberg.org/puregotk/puregotk/v4/gdk"
	"codeberg.org/puregotk/puregotk/v4/gio"
	"codeberg.org/puregotk/puregotk/v4/gtk"
	"codeberg.org/puregotk/puregotk/v4/pango"
)

func vbox(gap int32, kids ...*gtk.Widget) *gtk.Box {
	b := gtk.NewBox(gtk.OrientationVerticalValue, gap)
	for _, k := range kids {
		b.Append(k)
	}
	return b
}

func hbox(gap int32, kids ...*gtk.Widget) *gtk.Box {
	b := gtk.NewBox(gtk.OrientationHorizontalValue, gap)
	for _, k := range kids {
		b.Append(k)
	}
	return b
}

func label(s string, classes ...string) *gtk.Label {
	l := gtk.NewLabel("")
	l.SetText(s)
	l.SetWrap(true)
	l.SetXalign(0)
	for _, c := range classes {
		l.AddCssClass(c)
	}
	return l
}

func button(text string, fn func(), classes ...string) *gtk.Button {
	b := gtk.NewButtonWithLabel(text)
	b.SetValign(gtk.AlignCenterValue)
	for _, c := range classes {
		b.AddCssClass(c)
	}
	cb := func(gtk.Button) { fn() }
	b.ConnectClicked(&cb)
	return b
}

// styles adds the icons of the activity list. The theme has no fixed classes for
// their two colours: its accent may be any colour. Both colours follow the light
// and dark styles. A pair of arrows is as wide as a single icon, so that the text
// of all rows lines up.
func styles() {
	p := gtk.NewCssProvider()
	p.LoadFromString(`.did { min-width: 28px; -gtk-icon-size: 20px; }
box.did > image { -gtk-icon-size: 17px; }
box.did > image + image { margin-left: -6px; }
.uploaded { color: oklab(from var(--accent-blue) var(--standalone-color-oklab)); }
.downloaded { color: oklab(from var(--accent-green) var(--standalone-color-oklab)); }`)
	gtk.StyleContextAddProviderForDisplay(gdk.DisplayGetDefault(), p, uint32(gtk.STYLE_PROVIDER_PRIORITY_APPLICATION))
}

func icon(name string, classes ...string) *gtk.Image {
	i := gtk.NewImageFromIconName(name)
	for _, c := range classes {
		i.AddCssClass(c)
	}
	return i
}

func row(title, subtitle string) *adw.ActionRow {
	r := adw.NewActionRow()
	r.SetUseMarkup(false) // names come from files
	r.SetTitle(title)
	r.SetSubtitle(subtitle)
	return r
}

func group(title, text string) *adw.PreferencesGroup {
	g := adw.NewPreferencesGroup()
	g.SetTitle(html.EscapeString(title))
	g.SetDescription(html.EscapeString(text))
	return g
}

// page is a scrolling column of a comfortable width.
func page(kids ...*gtk.Widget) *gtk.Widget {
	b := vbox(24, kids...)
	b.SetMarginTop(24)
	b.SetMarginBottom(24)
	b.SetMarginStart(18)
	b.SetMarginEnd(18)
	c := adw.NewClamp()
	c.SetMaximumSize(560)
	c.SetChild(&b.Widget)
	s := gtk.NewScrolledWindow()
	s.SetPolicy(gtk.PolicyNeverValue, gtk.PolicyAutomaticValue)
	s.SetVexpand(true)
	s.SetChild(&c.Widget)
	return &s.Widget
}

func ellipsis(l *gtk.Label) *gtk.Label {
	l.SetWrap(false)
	l.SetEllipsize(pango.EllipsizeMiddleValue)
	return l
}

// short writes a path the way people do: ~/iCloud.
func short(p string) string {
	if home, err := os.UserHomeDir(); err == nil && (p == home || strings.HasPrefix(p, home+"/")) {
		return "~" + p[len(home):]
	}
	return p
}

func size(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%d MB", n>>20)
	case n > 0:
		return fmt.Sprintf("%d KB", max(1, n>>10))
	}
	return ""
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// chooseFolder opens the system's folder dialog.
func (u *ui) chooseFolder(title, start string, done func(path string)) {
	d := gtk.NewFileDialog()
	d.SetTitle(title)
	d.SetModal(true)
	for start != "/" && start != "" {
		if i, err := os.Stat(start); err == nil && i.IsDir() {
			break
		}
		start = filepath.Dir(start)
	}
	if start != "" {
		d.SetInitialFolder(gio.FileNewForPath(start))
	}
	var cb gio.AsyncReadyCallback = func(_, res, _ uintptr) {
		f, err := d.SelectFolderFinish(&gio.AsyncResultBase{Ptr: res})
		if err != nil || f == nil {
			return // cancelled
		}
		if p := f.GetPath(); p != "" {
			done(p)
		} else {
			u.toast("Choose a folder on this computer.")
		}
	}
	d.SelectFolder(&u.win.Window, nil, &cb, 0)
}

// into is where an iCloud folder called name goes when the user picks dir: dir
// itself if it already has that name, else a folder inside it.
func into(dir, name string) string {
	if filepath.Base(dir) == name {
		return dir
	}
	return filepath.Join(dir, name)
}

// ask shows a question. Each option is id, label, and optionally a style.
func (u *ui) ask(title, body string, done func(id string), options ...[3]string) {
	d := adw.NewAlertDialog("", "")
	d.SetHeading(title)
	d.SetBody(body)
	for _, o := range options {
		d.AddResponse(o[0], o[1])
		switch o[2] {
		case "suggested":
			d.SetResponseAppearance(o[0], adw.ResponseSuggestedValue)
			d.SetDefaultResponse(o[0])
		case "destructive":
			d.SetResponseAppearance(o[0], adw.ResponseDestructiveValue)
		}
	}
	d.SetCloseResponse("cancel")
	cb := func(_ adw.AlertDialog, id string) {
		if id != "cancel" {
			done(id)
		}
	}
	d.ConnectResponse(&cb)
	d.Present(&u.win.Widget)
}

// sheet shows content in a dialog with a title bar.
func (u *ui) sheet(title string, content *gtk.Widget) *adw.Dialog {
	d := adw.NewDialog()
	d.SetTitle(title)
	d.SetContentWidth(520)
	d.SetContentHeight(460)
	t := adw.NewToolbarView()
	h := adw.NewHeaderBar()
	t.AddTopBar(&h.Widget)
	t.SetContent(content)
	d.SetChild(&t.Widget)
	d.Present(&u.win.Widget)
	return d
}
