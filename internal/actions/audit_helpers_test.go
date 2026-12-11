package actions

import (
	"github.com/nickheyer/distroface/internal/db"
)

const auditSingleJob = `name: single
on: push
jobs:
  build:
    runs-on: ubuntu-latest
    steps: [{run: true}]
`

const auditMatrix = `name: matrix
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    strategy:
      matrix:
        n: [1, 2]
    steps: [{run: true}]
`

const auditNightly = `name: nightly
on:
  schedule:
    - cron: '* * * * *'
jobs:
  build:
    runs-on: ubuntu-latest
    steps: [{run: true}]
`

func (h *emitHarness) auditRunner() *db.ActionsRunner {
	h.t.Helper()
	runners, _, err := h.m.store.ListActionsRunners(h.ctx, db.ActionsScopeSystem, "", 0, 0)
	if err != nil || len(runners) == 0 {
		h.t.Fatalf("no runner: %v", err)
	}
	return runners[0]
}

// Second server process over the same database and storage
func (h *emitHarness) auditPeer() *Manager {
	return NewManager(h.m.store, h.m.git, h.m.forge, h.m.artifacts, h.m.auth, h.m.res, h.m.log)
}
