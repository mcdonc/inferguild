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

## Get the guild binary

The member verbs live in the `guild` binary. The hall serves a
release set under `/release`. The index page at `/release/` lists
it. The set holds one `guild` and one
`guildhall` tarball per platform, plus the `SHA256SUMS` checksum
file. Linux x86, Linux ARM, Apple Silicon Macs, and Windows x86
and ARM machines get a tarball. An Intel Mac does not.

The invite mail carries a signup link. The link starts with
the hall's URL. It also points at the agent recipe — the
`/guild-recipe` page on the hall's URL — which a coding agent
follows to set up the machine after you sign up. Halls with no
release set serve no recipe, and their mail omits the pointer.
The mail carries the docs link too: [the docs
site](https://mcdonc.github.io/inferguild/). It is the same link
in every hall.
The page after you join shows a one-liner for
the fetch. Swap the hall's URL in:

```bash
curl -fsSL https://guildhall.example/release/guild-$(uname -s | tr A-Z a-z)-$(uname -m | sed 's/x86_64/amd64/;s/aarch64\|arm64/arm64/').tar.gz | tar -xz guild
```

The `guild` binary unpacks into the current directory. Move it
somewhere on your `PATH`, or run it as `./guild`.

### On Windows

The same fetch in PowerShell. The Windows tarball holds
`guild.exe`, and the commands below call it that way. An ARM
machine swaps every `amd64` for `arm64`:

```powershell
curl.exe -fsSL https://guildhall.example/release/guild-windows-amd64.tar.gz -o guild-windows-amd64.tar.gz
tar -xzf guild-windows-amd64.tar.gz
.\guild.exe --version
```

Windows 10 from the April 2018 update on ships `curl.exe` and
`tar.exe` with the system, and the commands above use them. Move
`guild.exe` somewhere on your `PATH`, or run it as `.\guild.exe`.

Some halls serve no release set. Ask the founder for the install
command.

### Check the sums (optional)

The one-liner above skips the checksum check. To check the
download, fetch the tarball and the sums as files first, then
unpack. One file is checked, not the whole set. macOS ships
`shasum`, not `sha256sum`:

```bash
goos=$(uname -s | tr A-Z a-z)
case $(uname -m) in \
  x86_64) goarch=amd64 ;; aarch64|arm64) goarch=arm64 ;; esac
curl -fsSL https://guildhall.example/release/guild-$goos-$goarch.tar.gz \
  -o guild-$goos-$goarch.tar.gz
curl -fsSL https://guildhall.example/release/SHA256SUMS -o SHA256SUMS
sum="sha256sum -c -"
command -v sha256sum >/dev/null 2>&1 || sum="shasum -a 256 -c -"
if grep "guild-$goos-$goarch.tar.gz$" SHA256SUMS | $sum; then
  tar -xzf guild-$goos-$goarch.tar.gz
else
  echo "checksum failed: the download is tampered — nothing was extracted"
fi
```

The `if` gates the unpack. A failed check extracts nothing and
runs nothing.

On Windows the same check, in PowerShell — `Get-FileHash` stands
in for `sha256sum`:

```powershell
curl.exe -fsSL https://guildhall.example/release/guild-windows-amd64.tar.gz -o guild-windows-amd64.tar.gz
curl.exe -fsSL https://guildhall.example/release/SHA256SUMS -o SHA256SUMS
$sum = (Get-FileHash guild-windows-amd64.tar.gz -Algorithm SHA256).Hash.ToLower()
$m = Select-String -Path SHA256SUMS -Pattern 'guild-windows-amd64\.tar\.gz$'
$want = ""
if ($m) { $want = $m.Line.Split(' ')[0] }
if ($sum -eq $want) {
  tar -xzf guild-windows-amd64.tar.gz
} else {
  Write-Output "checksum failed: the download is tampered — nothing was extracted"
}
```

The `if` gates the unpack here too. A failed check extracts
nothing and runs nothing.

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
