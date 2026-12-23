---- MODULE Grid ----
EXTENDS Integers
VARIABLES a, b, c, d
vars == <<a, b, c, d>>
Init == a = 0 /\ b = 0 /\ c = 0 /\ d = 0
A == a < 20 /\ a' = a + 1 /\ UNCHANGED <<b, c, d>>
B == b < 20 /\ b' = b + 1 /\ UNCHANGED <<a, c, d>>
C == c < 20 /\ c' = c + 1 /\ UNCHANGED <<a, b, d>>
D == d < 20 /\ d' = d + 1 /\ UNCHANGED <<a, b, c>>
Next == A \/ B \/ C \/ D
Spec == Init /\ [][Next]_vars
Fine == a <= 20
====
