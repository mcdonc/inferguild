# Model proposals

A model the catalog does not carry needs the founder's approval.
A proposal is how you ask.

## How a proposal is made

You do not write a proposal. The daemon does.

Attach a model the catalog does not have yet. The daemon measures
the weights where they lie. It drafts the entry with every
technical fact filled in: the files, the quant, the context window,
the tier, and the price.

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
checked the bytes in place. The approval is the founder's word
that the entry is right.

## Next

- [Choosing a model](choosing-a-model.md)
- [Sharing your GPU](sharing-your-gpu.md)
