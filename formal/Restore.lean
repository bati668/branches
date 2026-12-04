import Lean

namespace Restore

inductive Backend where | arm | emulated | native | unknown
  deriving DecidableEq, Repr
inductive Target where | arm | x86 | other
  deriving DecidableEq, Repr

def compatible (b : Backend) (saved : Option String) (target : Target) (kvm : Bool)
    (running : Option String) (resume : Bool) : Prop :=
  running.isSome = true ∧ match b with
    | .arm => target = .arm ∧ kvm = false
    | .emulated => target = .x86 ∧ kvm = false ∧ (resume = false ∨ saved = running)
    | .native => target = .x86 ∧ kvm = true ∧ (resume = false ∨ saved = running)
    | .unknown => False

instance (b s t k v r) : Decidable (compatible b s t k v r) := by
  cases b <;> unfold compatible <;> infer_instance

theorem native_requires_kvm (s t k v r) (h : compatible .native s t k v r) : k = true :=
  h.2.2.1

theorem x86_resume_pins_version (b s t k v) (x86 : b = .native ∨ b = .emulated)
    (h : compatible b s t k v true) : s = v ∧ v.isSome = true := by
  rcases x86 with rfl | rfl <;> simp [compatible] at h <;> exact ⟨h.2.2.2, h.1⟩

theorem legacy_never_accepts_x86 (s k v r) : ¬ compatible .arm s .x86 k v r := by
  simp [compatible]

theorem unknown_backend_rejected (s t k v r) : ¬ compatible .unknown s t k v r := by
  simp [compatible]

end Restore
open Restore

def main : IO Unit := do
  let versions : List (Option String) := [none, some "9.1.2", some "9.1.3"]
  for (label,b) in [("arm64-tcg",Backend.arm),("amd64-tcg",.emulated),("amd64-kvm",.native),("unknown",.unknown)] do
    for saved in versions do
      for (arch,target) in [("aarch64",Target.arm),("x86_64",.x86),("other",.other)] do
        for kvm in [false,true] do
          for running in versions do
            for resume in [false,true] do
              let ok := decide (compatible b saved target kvm running resume)
              IO.println s!"{label} {saved.getD "-"} {arch} {kvm} {running.getD "-"} {resume} {ok}"
