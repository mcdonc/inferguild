# Choosing a model

The club's catalog is the **Book of Rates**. It lists every model,
its quant, and its price.

## See the models

The API lists the models a node is serving right now:

```bash
curl https://guildhall.example/v1/models \
  -H "authorization: Bearer $GUILD_KEY"
```

Offline, `guild catalog` shows the catalog your daemon last
accepted.

## Read an entry

- **The id** is the model and its quant. `qwen3-32b-q4` is Qwen3
  32B at quant q4.
- **The context** is how many tokens fit in one request.
- **The output cap** is the most tokens one reply may spend. It
  travels as `x-guild-max-output-tokens`. Send it as `max_tokens`.
  Do not guess a bigger number.
- **The price** is so many groats per thousand tokens in, and so
  many per thousand out.

## What a request costs

A request pays for its input tokens and its output tokens. The
output rate is usually the higher one. A long answer costs more
than a short one.

The hall checks the worst case before it routes. A request with no
`max_tokens` is priced at the hall's default budget. A large cap
near your floor can be refused where a small one would pass. The
refusal states the worst case.

## Thinking models

Some models think before they answer. Their label ends in `thinks`.

Thinking uses tokens. A cap below the model's thinking leaves no
room for the answer. The reply comes back empty. Give a thinking
model room in `max_tokens`.

## Tiers

Models sit in performance tiers. A tier is a VRAM band and an
expected speed band. The tier sets the price column. A bigger model
in a tier costs more.

## Live labels

A model's label shows live state. It may say how many nodes hold
it and how deep the queue is. A model with no node drops off the
list until a node serves it again.

## Propose a model

The catalog holds what the founder blessed. A model the catalog
does not carry needs a proposal. [Model proposals](model-proposals.md)
explains.
