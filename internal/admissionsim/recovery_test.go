package admissionsim

import (
	"maps"
	"slices"
	"testing"
)

func fixture() (*records, request) {
	full := capabilities{
		version: 1, authorities: 1, validUntil: 30, barrier: true, conditionalClose: true,
		sameSession: true, receipts: true, retainAll: true,
	}
	profile := requirements{isolation: "private", units: 1}
	s := &records{
		now: 5, term: 1, host: full, gateway: full,
		providers: map[string]capabilities{"blue": full, "green": full},
		current:   map[string]binding{}, registered: map[intent]request{},
		sessions: map[intent]string{}, state: map[intent]checks{},
		decisions: map[intent]request{}, demand: map[intent]request{}, withdrawn: map[intent]int{},
		claims: map[allocation]binding{}, writers: map[string]grant{}, grants: map[allocation]grant{},
		sending: map[intent]receipt{}, downstream: map[intent]receipt{}, done: map[intent]receipt{},
	}
	r := request{
		intent: intent{principal{"east", "project", "workflow"}, "run-1", "after-decision"},
		needs:  profile, binding: binding{profile, route{"blue", "small", 4}, "original", "rev-a", 2},
		workspace: "alpha", action: "continue", session: "native-1",
		generation: 3, eligible: 5, expires: 20,
	}
	s.register(r)
	return s, r
}

func (s *records) register(r request) {
	s.current[r.workspace] = r.binding
	s.registered[r.intent] = r
	s.sessions[r.intent] = r.session
	s.state[r.intent] = checks{ready: true, approved: true, authorized: true, withinLimits: true}
}

func require(t *testing.T, ok bool) {
	t.Helper()
	if !ok {
		t.Fatal("unexpected admission outcome")
	}
}

func TestCrashCuts(t *testing.T) {
	// Each prefix is both a cut after one commit and before the next.
	// Drop the worker, replies and all events. Only the journals survive.
	for cut, name := range []string{"before decision", "decision", "demand", "reservation", "grant", "send claim", "effect and receipt", "settled"} {
		t.Run(name, func(t *testing.T) {
			s, r := fixture()
			w := worker{s, s.term, nil}
			steps := []func() bool{
				func() bool { return s.decide(r.principal, r) },
				func() bool { return s.publish(r) },
				func() bool { return s.reserve(r, w.term) },
				func() bool { return s.provision(r, w.term) },
				func() bool { return w.claimSend(r) },
				func() bool { return w.send(r, true) },
				func() bool { return s.settle(r) },
			}
			for _, step := range steps[:cut] {
				require(t, step())
			}
			s.term++
			// Duplicate, reordered and missing hints all cause the same read.
			for range 3 {
				status := s.reconcile(r.intent)
				switch cut {
				case 0:
					require(t, status == "no intent" && len(s.writers) == 0 && len(s.effects) == 0)
				case 5:
					require(t, status == "need evidence" && len(s.effects) == 0 && !w.send(r, true))
				default:
					require(t, status == "complete" && len(s.writers) == 1 && len(s.writerStarts) == 1 && len(s.effects) == 1)
					require(t, s.effects[0].request == r && s.done[r.intent] == s.effects[0])
				}
			}
		})
	}
}

func TestLostAcknowledgment(t *testing.T) {
	s, r := fixture()
	w := worker{s, s.term, nil}
	require(t, s.decide(r.principal, r) && s.publish(r) && s.reserve(r, w.term) && s.provision(r, w.term))
	require(t, w.claimSend(r) && w.send(r, false))
	s.term++
	require(t, s.reconcile(r.intent) == "need evidence" && !w.send(r, true))
	stale := s.effects[0]
	stale.epoch--
	s.downstream[r.intent] = stale
	require(t, s.reconcile(r.intent) == "need evidence" && len(s.done) == 0)
	require(t, s.withdraw(r.principal, r))
	s.downstream[r.intent] = s.effects[0] // late proof, even after withdrawal
	require(t, s.reconcile(r.intent) == "complete" && len(s.effects) == 1)
}

func TestDuplicateAndSibling(t *testing.T) {
	s, r := fixture()
	prompt := r
	prompt.consumer = "editor"
	prompt.run = "task-2"
	prompt.transition = "prompt-1"
	prompt.action = "deliver"
	prompt.session = "native-2"
	s.register(prompt)
	require(t, !s.decide(prompt.principal, r))
	for _, item := range []request{r, prompt, r, prompt} {
		require(t, s.decide(item.principal, item) && s.publish(item) && s.reserve(item, s.term))
	}
	for _, mutate := range []func(*request){
		func(x *request) { x.action = "start" }, func(x *request) { x.session = "replacement" },
		func(x *request) { x.revision = "other" }, func(x *request) { x.eligible++ },
		func(x *request) { x.generation-- }, func(x *request) { x.epoch-- },
	} {
		x := r
		mutate(&x)
		require(t, !s.decide(x.principal, x) && !s.publish(x) && !s.withdraw(x.principal, x))
	}
	require(t, !s.withdraw(prompt.principal, r))
	s.term++
	require(t, !s.provision(r, s.term-1))
	for _, item := range []request{prompt, r, prompt} {
		require(t, s.provision(item, s.term))
	}
	// Two prompt workers contend for the same send. Only the first gets it.
	first, second := worker{s, s.term, nil}, worker{s, s.term, nil}
	require(t, first.claimSend(prompt) && !second.claimSend(prompt))
	duplicate := first
	require(t, first.send(prompt, true) && !second.send(prompt, true) && !duplicate.send(prompt, true))
	require(t, s.reconcile(r.intent) == "complete" && s.reconcile(prompt.intent) == "complete")
	require(t, len(s.demand) == 2 && len(s.claims) == 1 && len(s.grants) == 1 && len(s.writers) == 1 && len(s.writerStarts) == 1)
	require(t, len(s.effects) == 2 && s.effects[0].request == prompt && s.effects[1].request == r)
}

func TestNoSpeculativeWake(t *testing.T) {
	s, r := fixture()
	c := s.state[r.intent]
	c.paused, c.gated = true, true
	s.state[r.intent] = c
	require(t, s.decide(r.principal, r))
	for _, flags := range [][2]bool{{true, true}, {false, true}, {true, false}} {
		c.paused, c.gated = flags[0], flags[1]
		s.state[r.intent] = c
		require(t, s.reconcile(r.intent) == "blocked" && len(s.demand) == 0 && len(s.claims) == 0)
	}
	c.paused = false
	s.state[r.intent] = c
	require(t, s.reconcile(r.intent) == "complete" && len(s.effects) == 1)
}

func TestWithdrawOneDuringAllocation(t *testing.T) {
	s, r := fixture()
	other := r
	other.consumer = "terminal"
	other.session = "native-3"
	s.register(other)
	for _, item := range []request{r, other} {
		require(t, s.decide(item.principal, item) && s.publish(item) && s.reserve(item, s.term))
	}
	require(t, s.withdraw(r.principal, r) && s.withdraw(r.principal, r))
	s.term++
	require(t, !s.provision(r, s.term) && !s.decide(r.principal, r))
	require(t, s.reconcile(other.intent) == "complete" && s.reconcile(r.intent) == "blocked")
	require(t, len(s.effects) == 1 && s.effects[0].request == other && len(s.writers) == 1)
}

func TestRevocationAtEveryBoundary(t *testing.T) {
	changes := map[string]func(*records, request, *checks){
		"pause":         func(_ *records, _ request, c *checks) { c.paused = true },
		"cancel":        func(_ *records, _ request, c *checks) { c.canceled = true },
		"safety hold":   func(_ *records, _ request, c *checks) { c.safetyHold = true },
		"gate":          func(_ *records, _ request, c *checks) { c.gated = true },
		"readiness":     func(_ *records, _ request, c *checks) { c.ready = false },
		"approval":      func(_ *records, _ request, c *checks) { c.approved = false },
		"authorization": func(_ *records, _ request, c *checks) { c.authorized = false },
		"quota":         func(_ *records, _ request, c *checks) { c.withinLimits = false },
		"expired":       func(s *records, r request, _ *checks) { s.now = r.expires },
		"too early":     func(s *records, r request, _ *checks) { s.now = r.eligible - 1 },
		"owner transfer": func(s *records, r request, _ *checks) {
			b := r.binding
			b.owner = "successor"
			b.epoch++
			s.current[r.workspace] = b
		},
		"route switched": func(s *records, r request, _ *checks) {
			b := r.binding
			b.route.generation++
			s.current[r.workspace] = b
		},
		"changed checkout": func(s *records, r request, _ *checks) {
			b := r.binding
			b.revision = "rev-b"
			s.current[r.workspace] = b
		},
		"expired gateway discovery": func(s *records, _ request, _ *checks) { s.gateway.validUntil = s.now },
		"provider gone":             func(s *records, r request, _ *checks) { delete(s.providers, r.provider) },
		"withdrawn":                 func(s *records, r request, _ *checks) { s.withdraw(r.principal, r) },
	}
	for _, name := range slices.Sorted(maps.Keys(changes)) {
		change := changes[name]
		t.Run(name, func(t *testing.T) {
			for cut := 0; cut <= 4; cut++ {
				s, r := fixture()
				w := worker{s, s.term, nil}
				require(t, s.decide(r.principal, r))
				steps := []func() bool{
					func() bool { return s.publish(r) }, func() bool { return s.reserve(r, s.term) },
					func() bool { return s.provision(r, s.term) }, func() bool { return w.claimSend(r) },
					func() bool { return w.send(r, true) },
				}
				for _, step := range steps[:cut] {
					require(t, step())
				}
				c := s.state[r.intent]
				change(s, r, &c)
				s.state[r.intent] = c
				require(t, !steps[cut]())
				s.term++
				require(t, s.reconcile(r.intent) != "complete" && len(s.effects) == 0)
				if cut < 3 {
					require(t, len(s.writers) == 0)
				}
			}
		})
	}
}

func TestUntrustedEvidence(t *testing.T) {
	changes := map[string]func(*records, request){
		"wrong session":    func(s *records, r request) { s.sessions[r.intent] = "blank" },
		"stale grant":      func(s *records, r request) { g := s.grants[r.key()]; g.epoch--; s.grants[r.key()] = g },
		"writer uncertain": func(s *records, r request) { delete(s.writers, r.workspace) },
		"lost grant":       func(s *records, r request) { delete(s.grants, r.key()) },
	}
	for _, name := range slices.Sorted(maps.Keys(changes)) {
		change := changes[name]
		t.Run(name, func(t *testing.T) {
			s, r := fixture()
			require(t, s.decide(r.principal, r) && s.publish(r) && s.reserve(r, s.term) && s.provision(r, s.term))
			change(s, r)
			s.term++
			require(t, s.reconcile(r.intent) == "blocked" && len(s.effects) == 0)
		})
	}
}

func TestOptionalCapabilities(t *testing.T) {
	changes := map[string]func(*records){
		"ambiguous gateway": func(s *records) { s.gateway.authorities = 2 },
		"old gateway":       func(s *records) { s.gateway.version = 0 },
		"expired provider":  func(s *records) { c := s.providers["blue"]; c.validUntil = s.now; s.providers["blue"] = c },
		"no host fence":     func(s *records) { s.host.barrier = false },
		"unsafe close":      func(s *records) { s.host.conditionalClose = false },
		"no restoration":    func(s *records) { s.host.sameSession = false },
		"unknown version":   func(s *records) { s.host.version++ },
		"ambiguous":         func(s *records) { c := s.providers["blue"]; c.authorities++; s.providers["blue"] = c },
		"partial retention": func(s *records) { c := s.providers["blue"]; c.retainAll = false; s.providers["blue"] = c },
		"no receipts":       func(s *records) { s.host.receipts = false },
		"consumer alone":    func(s *records) { s.providers = nil },
	}
	for _, name := range slices.Sorted(maps.Keys(changes)) {
		change := changes[name]
		t.Run(name, func(t *testing.T) {
			s, r := fixture()
			change(s)
			require(t, s.decide(r.principal, r) && s.reconcile(r.intent) == "blocked" && len(s.claims) == 0)
		})
	}
	s, r := fixture()
	require(t, s.reconcile(r.intent) == "no intent" && len(s.claims) == 0) // provider alone
	r.provider = "green"
	r.consumer = "editor"
	s.register(r)
	delete(s.providers, "blue")
	require(t, s.decide(r.principal, r) && s.reconcile(r.intent) == "complete")
	require(t, s.effects[0].provider == "green")
}

func TestOldWriterSurvivesRouteChange(t *testing.T) {
	s, old := fixture()
	require(t, s.decide(old.principal, old) && s.publish(old) && s.reserve(old, s.term) && s.provision(old, s.term))
	next := old
	next.provider = "green"
	next.route.generation++
	next.epoch++
	next.owner = "successor"
	next.transition = "different-action"
	s.register(next)
	s.term++
	require(t, !s.withdraw(old.principal, old) && s.reconcile(old.intent) == "blocked")
	require(t, s.decide(next.principal, next) && s.reconcile(next.intent) == "blocked")
	require(t, len(s.writerStarts) == 1 && len(s.effects) == 0 && s.writers[old.workspace] == s.grants[old.key()])
}

func TestIncompatibleSiblingCannotShareGrant(t *testing.T) {
	for _, needs := range []requirements{
		{isolation: "shared", units: 1},
		{isolation: "private", units: 1, privileged: true},
		{isolation: "private", units: 2},
	} {
		s, r := fixture()
		require(t, s.decide(r.principal, r) && s.reconcile(r.intent) == "complete")
		other := r
		other.consumer = "other"
		other.needs = needs
		s.register(other)
		require(t, s.decide(other.principal, other) && s.reconcile(other.intent) == "blocked")
		require(t, len(s.effects) == 1 && len(s.writerStarts) == 1 && len(s.demand) == 1)
	}
}
