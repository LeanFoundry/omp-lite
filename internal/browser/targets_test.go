package browser

import (
	"context"
	"errors"
	"testing"
)

func TestChooseTargetPrecedence(t *testing.T) {
	targets := []TargetInfo{
		{ID: "user", Type: "page", Title: "Docs", URL: "https://docs.example/"},
		{ID: "managed", Type: "page", Title: "Plan", URL: "file:///plan.html"},
		{ID: "requested", Type: "page", Title: "Requested", URL: "https://requested.example/"},
		{ID: "blank", Type: "page", Title: "New Tab", URL: "about:blank"},
		{ID: "worker", Type: "service_worker", Title: "", URL: ""},
	}
	selection, err := ChooseTarget(targets, SelectOptions{
		ManagedTargetID: "managed",
		PageURL:         "https://requested.example/",
	})
	if err != nil {
		t.Fatal(err)
	}
	if selection.Target.ID != "managed" || selection.MatchedBy != "targetId" || !selection.SafeToNavigate {
		t.Fatalf("selection = %+v", selection)
	}

	selection, err = ChooseTarget(targets, SelectOptions{PageURL: "https://requested.example/"})
	if err != nil {
		t.Fatal(err)
	}
	if selection.Target.ID != "requested" || selection.MatchedBy != "url" {
		t.Fatalf("selection = %+v", selection)
	}

	selection, err = ChooseTarget(targets, SelectOptions{PageURLContains: "docs.example"})
	if err != nil {
		t.Fatal(err)
	}
	if selection.Target.ID != "user" || selection.MatchedBy != "urlContains" {
		t.Fatalf("selection = %+v", selection)
	}

	selection, err = ChooseTarget(targets, SelectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if selection.Target.ID != "blank" || selection.MatchedBy != "empty" {
		t.Fatalf("selection = %+v", selection)
	}
}

func TestChooseTargetMatchesTabName(t *testing.T) {
	targets := []TargetInfo{
		{ID: "user", Type: "page", Title: "Docs", URL: "https://docs.example/"},
		{ID: "named", Type: "page", Title: "Plan", URL: "file:///plan.html"},
		{ID: "blank", Type: "page", Title: "New Tab", URL: "about:blank"},
	}
	selection, err := ChooseTarget(targets, SelectOptions{TabName: "Plan"})
	if err != nil {
		t.Fatal(err)
	}
	if selection.Target.ID != "named" || selection.MatchedBy != "tabName" || !selection.SafeToNavigate {
		t.Fatalf("selection = %+v", selection)
	}
	// A requested URL still outranks the tab name.
	selection, err = ChooseTarget(targets, SelectOptions{PageURL: "https://docs.example/", TabName: "Plan"})
	if err != nil {
		t.Fatal(err)
	}
	if selection.Target.ID != "user" || selection.MatchedBy != "url" {
		t.Fatalf("selection = %+v", selection)
	}
	// An unknown name falls through to the empty tab.
	selection, err = ChooseTarget(targets, SelectOptions{TabName: "Missing"})
	if err != nil {
		t.Fatal(err)
	}
	if selection.Target.ID != "blank" || selection.MatchedBy != "empty" {
		t.Fatalf("selection = %+v", selection)
	}
}

func TestChooseTargetNeverPicksUnrelatedTab(t *testing.T) {
	targets := []TargetInfo{
		{ID: "user", Type: "page", Title: "Mail", URL: "https://mail.example/"},
		{ID: "worker", Type: "worker", URL: "https://mail.example/worker.js"},
	}
	// A title match is not permission to drive someone else's tab.
	if _, err := ChooseTarget(targets, SelectOptions{PageURL: "https://other.example/"}); !errors.Is(err, ErrNoTarget) {
		t.Fatalf("error = %v, want ErrNoTarget", err)
	}
}

func TestChooseTargetManagedIDMustBePage(t *testing.T) {
	targets := []TargetInfo{{ID: "w", Type: "worker"}, {ID: "b", Type: "page", URL: "about:blank"}}
	selection, err := ChooseTarget(targets, SelectOptions{ManagedTargetID: "w"})
	if err != nil {
		t.Fatal(err)
	}
	if selection.Target.ID != "b" {
		t.Fatalf("selected non-page target: %+v", selection)
	}
}

func TestAcquireTargetCreatesOnlyWhenAllowed(t *testing.T) {
	f := newFakeCDP(t, TargetInfo{ID: "user", Type: "page", Title: "Mail", URL: "https://mail.example/"})
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if _, err := client.AcquireTarget(context.Background(), SelectOptions{}); !errors.Is(err, ErrNoTarget) {
		t.Fatalf("error = %v, want ErrNoTarget", err)
	}

	selection, err := client.AcquireTarget(context.Background(), SelectOptions{AllowCreate: true, CreateURL: "data:text/html,<h1>test</h1>"})
	if err != nil {
		t.Fatal(err)
	}
	if !selection.Created || !selection.Owned || selection.MatchedBy != "created" {
		t.Fatalf("selection = %+v", selection)
	}
	if selection.Target.ID == "" || selection.Target.ID == "user" {
		t.Fatalf("created target = %+v", selection.Target)
	}
	createCmd, ok := f.command("Target.createTarget")
	if !ok {
		t.Fatal("Target.createTarget not sent")
	}
	if len(createCmd.Params) == 0 {
		t.Fatal("create params missing")
	}
}

func TestAcquireTargetReusesManagedWithoutCreating(t *testing.T) {
	f := newFakeCDP(t,
		TargetInfo{ID: "user", Type: "page", Title: "Mail", URL: "https://mail.example/"},
		TargetInfo{ID: "managed", Type: "page", Title: "Plan", URL: "file:///plan.html"},
	)
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	selection, err := client.AcquireTarget(context.Background(), SelectOptions{
		ManagedTargetID: "managed",
		AllowCreate:     true,
		CreateURL:       "about:blank",
	})
	if err != nil {
		t.Fatal(err)
	}
	if selection.Target.ID != "managed" || selection.Created {
		t.Fatalf("selection = %+v", selection)
	}
	if _, ok := f.command("Target.createTarget"); ok {
		t.Fatal("managed target should not create a tab")
	}
}

func TestTabsCloseOnlyOwnedTargets(t *testing.T) {
	f := newFakeCDP(t,
		TargetInfo{ID: "user", Type: "page", URL: "https://user.example/"},
		TargetInfo{ID: "temp", Type: "page", URL: "about:blank"},
	)
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	tabs := NewTabs()
	tabs.Record("temp")
	if !tabs.Owns("temp") || tabs.Owns("user") {
		t.Fatalf("ownership wrong: %+v", tabs.List())
	}
	closed, err := tabs.CloseOwned(context.Background(), client)
	if err != nil {
		t.Fatal(err)
	}
	if len(closed) != 1 || closed[0] != "temp" {
		t.Fatalf("closed = %v", closed)
	}
	if len(tabs.List()) != 0 {
		t.Fatalf("owned targets remain: %v", tabs.List())
	}
	ids := f.targetIDs()
	if len(ids) != 1 || ids[0] != "user" {
		t.Fatalf("targets after close = %v", ids)
	}
	if _, ok := f.command("Target.closeTarget"); !ok {
		t.Fatal("close command not sent")
	}
}

func TestTabsCloseOwnedToleratesMissingTarget(t *testing.T) {
	f := newFakeCDP(t)
	client, err := Dial(context.Background(), wsURLFor(t, f))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	tabs := NewTabs()
	tabs.Record("already-gone")
	closed, err := tabs.CloseOwned(context.Background(), client)
	if err != nil {
		t.Fatalf("missing target should be tolerated: %v", err)
	}
	if len(closed) != 1 || tabs.Owns("already-gone") {
		t.Fatalf("closed = %v owned = %v", closed, tabs.List())
	}
}
