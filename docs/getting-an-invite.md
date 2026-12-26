# Getting an invite

The guild is a private club. Nothing is open to strangers. You
need an invitation to join.

## How an invite is made

An invitation is two members' word.

1. A member writes the invite. It says who you are, your mailbox,
   and one line on why you belong here.
2. A second member signs it. No invite code exists until two
   members have signed.
3. The club mails the code to your mailbox. The mail says who
   invited you, who signed, and the reason.

The mail can fail. Your sponsor can then read the code to you by
hand.

## Keep the code private

Whoever holds the code becomes the member. Treat it like a key.

## Accept the invite

Open the link in the mail. The page shows who invited you, who
signed, and why. It shows the house rules beside them. Read the
rules.

Your mailbox is already on the invitation. You cannot change it
here. Type your display name. Tick the agreement. Press join.

The page prints your **member token**. It shows once. The club
cannot re-issue it. Store it now.

## Save your config

The page gives you a config file. It holds the hall's URL and your
token. Save it as `~/.config/guild/config.yaml`. Then make it
private:

```bash
chmod 600 ~/.config/guild/config.yaml
```

You are a member now.

## Rather use a terminal?

`guild join` does the same thing:

```bash
guild join <your-invite-code>
```

It prints the invite, asks for your name, and prints your token
once. It writes no config file. Save the token in your config file
as above.

Both doors make the same kind of member.

## Your member token and your API keys

Your member token is yours. It approves your machines and opens
your tab. It never goes into an app.

Apps get their own credential, an **API key**. You mint one key
per app. The next page shows how.

## Next

- [Using the API](using-the-api.md)
- [The guild CLI](guild-cli.md)
