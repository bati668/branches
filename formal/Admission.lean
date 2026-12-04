import Lean

namespace Admission

/-- A probe observes immutable occupancy during this model step. true means held. -/
def firstFree : List Bool → Option Nat
  | [] => none
  | false :: _ => some 0
  | true :: rest => (firstFree rest).map Nat.succ

theorem exhausted_iff_full (slots : List Bool) : firstFree slots = none ↔ false ∉ slots := by
  induction slots with
  | nil => simp [firstFree]
  | cons busy rest ih => cases busy <;> simp [firstFree, ih]

theorem grants_free_slot (slots : List Bool) (i : Nat) (h : firstFree slots = some i) :
    slots[i]? = some false := by
  induction slots generalizing i with
  | nil => simp [firstFree] at h
  | cons busy rest ih =>
    cases busy with
    | false => simp [firstFree] at h; subst i; simp
    | true =>
      cases hp : firstFree rest with
      | none => simp [firstFree, hp] at h
      | some j => simp [firstFree, hp] at h; subst i; simpa using ih j hp

theorem earlier_slots_held (slots : List Bool) (i j : Nat)
    (h : firstFree slots = some i) (earlier : j < i) : slots[j]? = some true := by
  induction slots generalizing i j with
  | nil => simp [firstFree] at h
  | cons busy rest ih =>
    cases busy with
    | false => simp [firstFree] at h; omega
    | true =>
      cases hp : firstFree rest with
      | none => simp [firstFree, hp] at h
      | some k =>
        simp [firstFree, hp] at h
        subst i
        cases j with
        | zero => simp
        | succ j => simpa using ih k j hp (by omega)

end Admission

def main : IO Unit := do
  for n in [1:7] do
    for mask in [:2^n] do
      let slots := (List.range n).map (fun i => mask.testBit i)
      let chosen := match Admission.firstFree slots with
        | none => "-"
        | some i => toString i
      IO.println s!"{n}\t{mask}\t{chosen}"
