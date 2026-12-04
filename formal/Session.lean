import Lean

namespace Session

inductive State where | empty | active | publish | discard
  deriving DecidableEq, Repr
inductive Event where | ok | fail | trial | commit | abort
  deriving DecidableEq, Repr

def step : State → Event → State
  | .publish, _ => .publish
  | .discard, _ => .discard
  | s, .trial => s
  | _, .ok => .active
  | .active, .commit => .publish
  | _, _ => .discard

def run (s : State) (events : List Event) := events.foldl step s

theorem empty_commit_discards : step .empty .commit = .discard := rfl

theorem trial_preserves_state (s : State) : step s .trial = s := by cases s <;> rfl

theorem trial_erasure (s : State) (events : List Event) :
    run s (events.filter (· != .trial)) = run s events := by
  induction events generalizing s with
  | nil => rfl
  | cons e es ih =>
    cases e <;> simp [run, List.filter, trial_preserves_state] at ih ⊢ <;> apply ih

/-- Evaluate always ends an unpublished session with abort and never sends commit. -/
theorem evaluation_discards (s : State) (hs : s ≠ .publish) (events : List Event)
    (h : Event.commit ∉ events) : run s (events ++ [.abort]) = .discard := by
  induction events generalizing s with
  | nil => cases s <;> simp_all [run, step]
  | cons e es ih =>
    have he : e ≠ .commit := fun eq => h (by simp [eq])
    have tail : Event.commit ∉ es := fun hm => h (List.mem_cons_of_mem _ hm)
    show run (step s e) (es ++ [.abort]) = .discard
    apply ih _ _ tail
    cases s <;> cases e <;> simp_all [step]

theorem discard_is_final (events : List Event) : run .discard events = .discard := by
  induction events with
  | nil => rfl
  | cons e es ih => cases e <;> exact ih

theorem publish_is_final (events : List Event) : run .publish events = .publish := by
  induction events with
  | nil => rfl
  | cons e es ih => cases e <;> exact ih

theorem failing_command_discards (events : List Event) :
    run .active (.fail :: events) = .discard := discard_is_final events

theorem abort_discards (events : List Event) :
    run .active (.abort :: events) = .discard := discard_is_final events

theorem successes_stay_private (n : Nat) :
    run .active (List.replicate n .ok) = .active := by
  induction n with
  | zero => rfl
  | succ n ih => simpa [run, List.replicate, step] using ih

theorem publish_requires_commit (s : State) (e : Event)
    (openState : s = .empty ∨ s = .active) :
    step s e = .publish ↔ s = .active ∧ e = .commit := by
  rcases openState with rfl | rfl <;> cases e <;> decide

end Session

open Session
def stateName : State → String
  | .empty => "empty" | .active => "active" | .publish => "publish" | .discard => "discard"
def eventName : Event → String
  | .ok => "ok" | .fail => "fail" | .trial => "trial" | .commit => "commit" | .abort => "abort"
def main : IO Unit := do
  for s in [State.empty, .active, .publish, .discard] do
    for e in [Event.ok, .fail, .trial, .commit, .abort] do
      IO.println s!"{stateName s}\t{eventName e}\t{stateName (step s e)}"
