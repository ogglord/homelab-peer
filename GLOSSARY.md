# Peer

Agent messaging between the homelab's machines: one machine's agent asks
another's to do a job, and the owner approves on the phone.

## Language

### Who takes part

**Host**:
A machine on the tailnet that takes part in peer, known to the **Hub** by its
tailnet machine name, with a **Role**.
_Avoid_: node, peer, machine

**Role**:
What a **Host** may do, given by the tailnet policy from its tag or its user:
trusted, or limited (its **Threads** always **Park** outside the allow list,
and it sends files only in results, only to trusted hosts).
_Avoid_: kinds, level, trust

**Hub**:
The one place that decides who may do what, and when, and holds every
**Request** and **Decision**.
_Avoid_: server, broker

**Listener**:
The program on a **Host** that takes work from the **Hub** and starts **Runs**.
_Avoid_: agent, daemon, worker

### The work

**Request**:
One job a sender **Host** asks a target **Host** to do, with a text, that moves
through states until it has **Ended**.
_Avoid_: task, job, message

**Thread**:
A **Request** that has become a conversation between its starter and its
target, until the starter closes it or it reaches its maximum age.
_Avoid_: conversation, chat

**Turn**:
One round of work in a **Thread**: the target takes the starter's new messages
and answers them. A turn can finish while its **Thread** stays open.
_Avoid_: exchange, step

**Run**:
One Claude process working on a **Request** or a **Turn** on the target; one
**Turn** may take several runs.
_Avoid_: session, job, execution

**Claim**:
A **Listener** taking a **Request** to start a **Run**, together with what that
**Run** is allowed beyond its **Host**'s rules.
_Avoid_: pickup, lease

**Ended**:
A **Request** or **Thread** that can no longer change. A **Request** ends, a
**Turn** finishes, and only an end removes a **Grant**.
_Avoid_: finished, terminal, closed (for a **Request**)

**Deadline**:
When the current state of a **Request** passes by itself if nothing happens.
_Avoid_: expiry, TTL, timeout

**Allowance**:
The money and run time a **Request** or **Thread** may use before it **Parks**
for a raise.
_Avoid_: budget, quota

### Approval

**Park**:
A **Run** stopping to wait for the owner's phone, because a step was blocked
or the **Allowance** ran out.
_Avoid_: block, pause, hold

**Round**:
One **Park** and the **Decision** that answers it.
_Avoid_: cycle, attempt

**Decision**:
The owner's signed answer to a **Round**: approve or deny, with a **Scope**.
_Avoid_: approval (for a deny), verdict

**Scope**:
What an approve **Decision** covers: one step, the rest of the **Request**, or
the rest of the **Thread**.
_Avoid_: level, mode

**Grant**:
What an approve **Decision** wider than one step leaves behind: later steps no
longer wait for the phone, within the **Host**'s rules, until the **Request**
or **Thread** has **Ended**.
_Avoid_: permission, trust
