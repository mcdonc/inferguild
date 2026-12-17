# Joining a guild — the member journey

Written for the member, not the engineer: this is the experience the
software must deliver. The machinery behind each step lives in
[PROTOCOL.md](PROTOCOL.md) and [DESIGN.md](DESIGN.md) — pointers at
the bottom. Commands and URLs are the target shape, not yet real.

---

## 1. You get invited

The guild is a private club — a friend who's already in sends you a
link. Nothing is open to strangers.

## 2. You sign up and read the rules

The link takes you to the club's web page. You make an account with
your email, read the one-page house rules (the short version: "be
fair, don't be a creep, nobody here gets paid"), and agree. That's it
— you're a member.

## 3. If you just want to use AI

Copy your personal key from your account page, paste it into any app
that accepts a custom OpenAI-compatible provider, and you're off. It
works exactly like the AI services you already know — same apps, same
screens — except the computers answering you belong to your friends.

You run a tab, like at a bar: you start at zero, using the club takes
you slightly negative, and there's a limit to how far negative you can
go. That limit is your fairness line.

## 4. If you have a computer with a graphics card, you can also help

One command:

```
curl -fsSL https://guildhall.example/beadle.sh | sh
```

The installer does the rest, checking with you before each step:

- It looks at your machine — what graphics card, how much free disk —
  and picks the right build of the software for your hardware. The
  same flow whether your card is NVIDIA, AMD, Intel, or a Mac.
- It installs one small background program (the **beadle**), with its
  own engine inside — nothing else to install. It asks for your admin
  password once and sets the program up as a system service running
  under its own limited account. It never opens your computer to the
  internet — it only makes outgoing calls, like a browser.
- It shows you a link. You click it, you're already signed in from
  step 2, you press "yes, that's my machine." Now the club knows that
  computer is yours.
- It downloads one or two of the models the club uses — a few
  gigabytes, checked against tampering on arrival.
- It runs a quick speed test: *how fast is your card, really?* If your
  machine is too slow to help, it says so honestly and stops — no harm
  done. You can still use the club as in step 3.

More than one computer? Run the same command on each one. Every
machine shows its own link, and clicking it adds that computer to
the same account. All your machines earn into the one tab, and each
one is paused, updated, or uninstalled on its own.

## 5. Then… nothing

The program sits quietly in the background. When your computer is
idle, it answers other members' requests, and your tab earns credit
back — which pays for your own usage later. When you start a game or
real work, it notices within moments, steps aside on its own, and
gives the memory back — and you can always just tell it to knock it
off: `beadle pause`.

## 6. Checking in

One command — `guild status`, or your account page — shows your
balance, your limit, and what each of your machines has been up to. If you ever
run your tab down to
the limit, the choices are simple: wait, help more, or (in some
guilds) chip in a few dollars a month like club dues.

## 7. Leaving

One command uninstalls everything. No residue.

---

That's the entire experience: *invite, sign up, paste one command,
click one link, forget it exists* — and from then on your AI usage
costs roughly your electric bill, requests you mark private stay on
your own machine, and the "AI company" that serves you is a club your
friends run on hardware they already own.

## What each step is, mechanically

| Step | The machinery (for builders) |
| ---- | ---------------------------- |
| invite + house rules | private guild, real identity, AUP — [DESIGN: lawfulness](DESIGN.md#lawfulness) |
| use-only membership | API key + the floor — [DESIGN: economics](DESIGN.md#economics-v1--mutual-credit-spend-into-debt) |
| the installer | backend bundles, hardware detection, self-benchmark, sandboxed unit — [DESIGN: distribution](DESIGN.md#beadle-distribution) |
| "yes, that's my machine" | the account-link device flow — [PROTOCOL §2](PROTOCOL.md#2-linking-a-new-node-device-flow) |
| adding another computer | one node per box, all owned by the one member account — [DESIGN: node anatomy](DESIGN.md#node-anatomy) |
| checked model downloads | signed catalog, verify-before-load — [PROTOCOL §4](PROTOCOL.md#4-catalog--guildhall-to-beadle) |
| steps aside on its own | local-first pause — [PROTOCOL §3](PROTOCOL.md#3-capacity-advertisement--beadle--guildhall) |
| the tab and its limit | spend-into-debt, floors, delivery-based credit — [DESIGN: economics](DESIGN.md#economics-v1--mutual-credit-spend-into-debt) |
| `guild status` | the beadle CLI's status surface — [DESIGN: client integration](DESIGN.md#client-integration--a-guild-is-a-provider) |
