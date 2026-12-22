package main

import (
	"fmt"

	"codeberg.org/puregotk/puregotk/v4/adw"
	"codeberg.org/puregotk/puregotk/v4/gtk"

	"github.com/biomassa/licloud/internal/ipc"
)

// signInView is the password step and the code step. It is used by the guided
// start and by the Account page.
func (u *ui) signInView(appleID string, done func()) *gtk.Widget {
	steps := gtk.NewStack()
	steps.SetVhomogeneous(false)

	// Step 1: the password.
	g := group("Sign in to iCloud", "Your password goes only to Apple and isn't saved.")
	id := adw.NewEntryRow()
	id.SetTitle("Apple ID")
	id.SetText(appleID)
	pw := adw.NewPasswordEntryRow()
	pw.SetTitle("Password")
	g.Add(&id.Widget)
	g.Add(&pw.Widget)
	bad := label("", "error")
	bad.SetVisible(false)
	var signIn, submit func()
	ok := button("Sign in", func() { signIn() }, "suggested-action", "pill")
	ok.SetHalign(gtk.AlignCenterValue)

	// Step 2: the code.
	g2 := group("Enter the code", "")
	code := adw.NewEntryRow()
	code.SetTitle("Code")
	g2.Add(&code.Widget)
	bad2 := label("", "error")
	bad2.SetVisible(false)
	ok2 := button("Continue", func() { submit() }, "suggested-action", "pill")
	ok2.SetHalign(gtk.AlignCenterValue)
	fail := func(l *gtk.Label, s string) {
		l.SetText(s)
		l.SetVisible(s != "")
	}

	how := ""
	var byText *gtk.Button
	request := func(sms bool) {
		fail(bad2, "")
		g2.SetDescription("Asking Apple for a code…")
		code.SetText("")
		ok2.SetSensitive(false)
		var c ipc.Code
		u.call("code", ipc.Args{SMS: sms}, &c, func(err error) {
			ok2.SetSensitive(true)
			if err != nil {
				g2.SetDescription("")
				fail(bad2, "Apple didn't send a code: "+err.Error())
				return
			}
			how = c.How
			byText.SetVisible(how != "sms")
			if how == "sms" {
				g2.SetDescription(fmt.Sprintf("Apple sent a code to %s.", c.Hint))
			} else {
				g2.SetDescription("Allow the prompt on your iPhone or Mac, then type the code it shows.")
			}
			code.GrabFocus()
		})
	}
	again := button("Send a new code", func() { request(how == "sms") }, "flat")
	byText = button("Text me a code instead", func() { request(true) }, "flat")
	again.SetHalign(gtk.AlignCenterValue)
	byText.SetHalign(gtk.AlignCenterValue)

	signIn = func() {
		fail(bad, "")
		if id.GetText() == "" || pw.GetText() == "" {
			fail(bad, "Enter your Apple ID and password.")
			return
		}
		ok.SetSensitive(false)
		var c ipc.Code
		a := ipc.Args{AppleID: id.GetText(), Password: pw.GetText()}
		pw.SetText("") // not kept here either
		u.call("signin", a, &c, func(err error) {
			ok.SetSensitive(true)
			switch {
			case err != nil:
				fail(bad, err.Error())
			case c.Needed:
				steps.SetVisibleChildName("code")
				request(false)
			default:
				done()
			}
		})
	}
	submit = func() {
		fail(bad2, "")
		ok2.SetSensitive(false)
		var c ipc.Code
		u.call("submit", ipc.Args{Code: code.GetText()}, &c, func(err error) {
			ok2.SetSensitive(true)
			switch {
			case err != nil:
				fail(bad2, err.Error())
			case !c.OK && how == "sms":
				fail(bad2, "That code isn't right. Check the text message and try again.")
			case !c.OK:
				fail(bad2, "That code isn't right. Ask for a new one.")
			default:
				done()
			}
		})
	}
	enter := func(adw.EntryRow) { signIn() }
	pw.ConnectEntryActivated(&enter)
	enter2 := func(adw.EntryRow) { submit() }
	code.ConnectEntryActivated(&enter2)

	steps.AddNamed(&vbox(18, &g.Widget, &bad.Widget, &ok.Widget).Widget, "password")
	steps.AddNamed(&vbox(18, &g2.Widget, &bad2.Widget, &ok2.Widget, &again.Widget, &byText.Widget).Widget, "code")
	return &steps.Widget
}

// setupView is the guided first start: sign in, choose folders, choose where
// they go.
func (u *ui) setupView() *gtk.Widget {
	steps := gtk.NewStack()
	steps.SetTransitionType(gtk.StackTransitionTypeSlideLeftValue)
	steps.AddNamed(page(u.signInView("", func() {
		steps.AddNamed(u.addView(true, func() {
			// Asking for the service at login was part of the setup decisions.
			u.call("set-autostart", ipc.Args{Yes: true}, nil, nil)
			u.showMain()
		}), "folders")
		steps.SetVisibleChildName("folders")
	})), "signin")
	t := adw.NewToolbarView()
	h := adw.NewHeaderBar()
	t.AddTopBar(&h.Widget)
	t.SetContent(&steps.Widget)
	return &t.Widget
}
