// A discrete model of proposed contracts. Nothing here opens a workspace.
package admissionsim

// The host supplies authenticated identities. All identifiers are synthetic.
// A transition is stable across delivery retries, gate notifications and leaders.
type principal struct {
	host, project, consumer string
}

type intent struct {
	principal
	run, transition string
}

type route struct {
	provider, pool string
	generation     int
}

type requirements struct {
	isolation  string
	privileged bool
	units      int
}

type binding struct {
	profile requirements
	route
	owner, revision string
	epoch           int
}

type request struct {
	needs requirements
	intent
	binding
	workspace, action, session    string
	generation, eligible, expires int
}

// A vector of authoritative facts read under the host barrier. A decision
// alone is insufficient. None of these facts come from a grant or an event.
type checks struct {
	ready, approved, authorized, withinLimits bool
	paused, gated, safetyHold, canceled       bool
}

type capabilities struct {
	version, authorities, validUntil                            int
	barrier, conditionalClose, sameSession, receipts, retainAll bool
}

type allocation struct {
	workspace string
	route
}

// One physical operation can serve several independent intents. The writer
// proof belongs to the workspace. Each native session is verified separately.
type grant struct {
	allocation
	binding
	writer string
}

type receipt struct {
	request
	writer string
}

// Separate journals in the model. The only communication is typed snapshots
// or conditional operations. The effects slice is a test oracle, never queried
// by recovery. There is deliberately no reliable event stream.
type records struct {
	now, term                 int
	host, gateway             capabilities
	providers                 map[string]capabilities
	current                   map[string]binding
	registered                map[intent]request
	sessions                  map[intent]string
	state                     map[intent]checks
	decisions, demand         map[intent]request
	withdrawn                 map[intent]int
	claims                    map[allocation]binding
	writers                   map[string]grant
	grants                    map[allocation]grant
	sending, downstream, done map[intent]receipt
	effects                   []receipt
	writerStarts              []grant
}

func (r request) key() allocation { return allocation{r.workspace, r.route} }

func (c capabilities) validAt(now int) bool {
	return c.version == 1 && c.authorities == 1 && now < c.validUntil &&
		c.sameSession && c.receipts
}

func (s *records) supported(r request) bool {
	c := s.providers[r.provider]
	return s.host.validAt(s.now) && s.host.barrier && s.host.conditionalClose &&
		s.gateway.validAt(s.now) && s.gateway.retainAll &&
		c.validAt(s.now) && c.retainAll && r.needs == r.profile
}

// The decision and its pending continuation are one durable source write.
// A conflicting payload cannot reset an old identity's age or completion.
func (s *records) decide(caller principal, r request) bool {
	if caller != r.principal || s.registered[r.intent] != r ||
		s.current[r.workspace] != r.binding || r.generation <= s.withdrawn[r.intent] {
		return false
	}
	if old, ok := s.decisions[r.intent]; ok {
		return old == r
	}
	s.decisions[r.intent] = r
	return true
}

func (s *records) withdraw(caller principal, r request) bool {
	if caller != r.principal || s.decisions[r.intent] != r || s.current[r.workspace] != r.binding {
		return false
	}
	s.withdrawn[r.intent] = r.generation
	return true
}

func (s *records) eligible(r request) bool {
	c := s.state[r.intent]
	return s.registered[r.intent] == r && s.decisions[r.intent] == r &&
		s.supported(r) && s.current[r.workspace] == r.binding &&
		r.generation > s.withdrawn[r.intent] && r.eligible <= s.now && s.now < r.expires &&
		c.ready && c.approved && c.authorized && c.withinLimits &&
		!c.paused && !c.gated && !c.safetyHold && !c.canceled
}

func (s *records) required(r request, term int) bool {
	return term == s.term && s.demand[r.intent] == r && s.eligible(r)
}

// One step per durable boundary. Re-evaluate the authoritative request even
// when waking up for a sibling, a duplicate notification or a stale leader.
func (s *records) publish(r request) bool {
	if !s.eligible(r) {
		return false
	}
	if old, ok := s.demand[r.intent]; ok {
		return old == r
	}
	s.demand[r.intent] = r
	return true
}

// Called for the selected candidate only (pool selection is tested separately).
func (s *records) reserve(r request, term int) bool {
	if !s.required(r, term) {
		return false
	}
	if b, ok := s.claims[r.key()]; ok {
		return b == r.binding
	}
	if _, occupied := s.writers[r.workspace]; occupied {
		return false
	}
	s.claims[r.key()] = r.binding
	return true
}

// Provider commit. The hypothetical conditional writer operation and its
// receipt are atomic. Without this primitive admission must remain disabled.
func (s *records) provision(r request, term int) bool {
	if !s.required(r, term) || s.claims[r.key()] != r.binding {
		return false
	}
	if g, exists := s.grants[r.key()]; exists {
		return s.valid(r, g)
	}
	if _, occupied := s.writers[r.workspace]; occupied {
		return false
	}
	g := grant{r.key(), r.binding, "writer-" + r.workspace}
	s.writerStarts = append(s.writerStarts, g)
	s.writers[r.workspace] = g
	s.grants[r.key()] = g
	return true
}

func (s *records) valid(r request, g grant) bool {
	return g.allocation == r.key() && g.binding == r.binding && g.writer != "" &&
		s.writers[r.workspace] == g && s.claims[r.key()] == r.binding
}

func (s *records) dispatchable(r request, term int) bool {
	return s.required(r, term) && s.valid(r, s.grants[r.key()]) &&
		r.session != "" && s.sessions[r.intent] == r.session
}

type worker struct {
	*records
	term int
	// A send right is volatile, single-use and never reconstructed from "sending".
	permit *receipt
}

func (w *worker) claimSend(r request) bool {
	if !w.dispatchable(r, w.term) || w.permit != nil {
		return false
	}
	if _, exists := w.sending[r.intent]; exists {
		return false
	}
	p := receipt{r, w.grants[r.key()].writer}
	w.sending[r.intent] = p
	w.permit = &p
	return true
}

// Simulate the final barrier and downstream effect. A missing downstream
// receipt can also mean the effect happened but confirmation was lost.
func (w *worker) send(r request, saveReceipt bool) bool {
	if w.permit == nil || w.permit.request != r {
		return false
	}
	p := *w.permit
	*w.permit = receipt{} // consume even if the barrier now refuses delivery
	w.permit = nil
	if !w.dispatchable(r, w.term) || w.sending[r.intent] != p || w.grants[r.key()].writer != p.writer {
		return false
	}
	w.effects = append(w.effects, p)
	if saveReceipt {
		w.downstream[r.intent] = p
	}
	return true
}

func (s *records) settle(r request) bool {
	p, exists := s.sending[r.intent]
	if !exists || p.request != r || s.downstream[r.intent] != p {
		return false
	}
	// A historical receipt can settle an old send even after cancellation.
	// It grants no right to send again.
	s.done[r.intent] = p
	return true
}

// Startup/timer scan of the authoritative source, with no event argument.
// Status lookup never launches a probe. Unknown effects require evidence.
func (s *records) reconcile(id intent) string {
	r, ok := s.decisions[id]
	if !ok {
		return "no intent"
	}
	if completed, ok := s.done[id]; ok {
		if completed.request == r && s.sending[id] == completed {
			return "complete"
		}
		return "need evidence"
	}
	if _, sent := s.sending[id]; sent {
		if s.settle(r) {
			return "complete"
		}
		return "need evidence"
	}
	w := worker{s, s.term, nil}
	if !s.publish(r) || !s.reserve(r, s.term) || !s.provision(r, s.term) ||
		!w.claimSend(r) || !w.send(r, true) || !s.settle(r) {
		return "blocked"
	}
	return "complete"
}
