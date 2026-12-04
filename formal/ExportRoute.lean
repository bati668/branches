import Lean

namespace ExportRoute

inductive Request where | auto | console | virtio | unknown deriving DecidableEq, Repr
inductive Device where | console | virtio deriving DecidableEq, Repr

def select (available : Bool) : Request → Option Device
  | .auto => if available then some .virtio else some .console
  | .console => some .console
  | .virtio => if available then some .virtio else none
  | .unknown => none

theorem selected_bulk_has_device (available : Bool) (r : Request)
    (h : select available r = some .virtio) : available = true := by
  cases available <;> cases r <;> simp [select] at *

theorem missing_explicit_device_fails : select false .virtio = none := rfl
theorem automatic_keeps_console_for_legacy : select false .auto = some .console := rfl

end ExportRoute

open ExportRoute

def main : IO Unit := do
  for available in [false,true] do
    for (label, r) in [("auto",Request.auto),("console",.console),("virtio",.virtio),("other",.unknown)] do
      let result := match select available r with
        | some .console => "console"
        | some .virtio => "virtio"
        | none => "reject"
      IO.println s!"{available} {label} {result}"
