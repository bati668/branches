import Lean

namespace Review

/-- The wrapper may ask the CLI to publish only after the caller and every command agree. -/
def request (results : List Bool) (approve : Bool) : Bool :=
  !results.isEmpty && results.all id && approve

def delivered (results : List Bool) (approve : Bool) (ack : Option String) : Option String :=
  if request results approve then ack else none

theorem failed_command_blocks (before after : List Bool) (approve : Bool) :
    request (before ++ false :: after) approve = false := by
  simp [request, List.all_append]

theorem successful_delivery (results : List Bool) (approve : Bool) (ack : Option String) (r : String) :
    delivered results approve ack = some r ↔
      results ≠ [] ∧ (∀ x ∈ results, x = true) ∧ approve = true ∧ ack = some r := by
  cases results with
  | nil => simp [delivered, request]
  | cons x xs =>
    cases x <;> cases approve <;> simp [delivered, request, List.all_eq_true, and_assoc]

theorem lost_ack_has_no_receipt (results : List Bool) (approve : Bool) :
    delivered results approve none = none := by simp [delivered]

end Review

def main : IO Unit := do
  for n in [:4] do
    for mask in [:2^n] do
      let results := (List.range n).map (fun i => mask.testBit i)
      for approve in [false, true] do
        for acknowledged in [false, true] do
          let ack := if acknowledged then some "reviewed-generation" else none
          let receipt := (Review.delivered results approve ack).getD "-"
          IO.println s!"{n}\t{mask}\t{approve}\t{acknowledged}\t{Review.request results approve}\t{receipt}"
