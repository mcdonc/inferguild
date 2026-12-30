# Model proposals

A model the catalog does not carry needs the founder's approval.
A proposal is how you ask.

## How a proposal is made

You do not write a proposal. The daemon does.

Attach a model the catalog does not have yet. The daemon measures
the weights where they lie. It drafts the entry with every
technical fact filled in: the files, the quant, the context window,
the tier, and the price.

An appliance box has no weights to measure. Its model attaches
through the declared lane (see sharing-your-gpu.md). The draft
carries the stated quant and the context. It carries no files.
The box's gpu goes out in the node's advertisement, not the draft.

The draft goes to the founder's queue. You do nothing more.

## The founder decides

- **Approved**: your model arrives with the next catalog update.
  Your node starts serving on its own. No restart.
- **Declined**: the reason is recorded. `guild status` shows it.
  The mail carries the reason and the doors that follow from it.

The verdict arrives by mail as well, when the hall has mail set up.

## Check the state

```bash
guild status
```

It shows each of your models and whether the founder has blessed
it. A model not yet blessed is not in the offer.

## What the approval is not

The approval is not a check of your machine. The daemon already
checked the bytes in place. On the declared lane there are no
bytes, and the approval blesses the stated facts. Either way it
is the founder's word that the entry is right.

## Pull your model back out

You can take your own model out of the catalog.

```bash
guild catalog delist qwen3-14b-q4
```

The hall checks that the entry came from your proposal. If it did,
the entry leaves the Book of Rates. The nodes serving it drop it
from the advertisement within the catalog watch's poll interval. No
restart. In-flight work finishes. The hall also tells your connected
nodes to drop the model from their engine config, so a restart does
not re-propose it. The reply counts the machines it reached. The
founder hears about it by mail, when the hall has mail set up.

An entry the founder added by hand, or one the hall booted with
from the seed, has no owner. The hall refuses your delist. The
founder removes it with the same command: the founder may delist
any entry. The founder's delist tells every connected node in the
hall to drop the model, not only the founder's own machines, and
no mail goes out for it. When the founder delists an entry you
proposed, your history shows the model leaving at the founder's
hand.

A machine that was offline is not reached. When it reconnects, the
catalog update stops it advertising the model. Its engine config
still keeps the model, until you remove it by hand. If the delisted
model is your last one, the config keeps it rather than leave the
config unbootable. Drop that model by hand. A node that kept the
model re-proposes it after a restart, like any other uncataloged
model, and the founder decides again.

## Next

- [Choosing a model](choosing-a-model.md)
- [Sharing your GPU](sharing-your-gpu.md)
