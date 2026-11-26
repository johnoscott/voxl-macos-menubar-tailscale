# Voxl Control

A macOS menu bar app and a small service that start, stop, configure and publish [voxl](https://github.com/tembo/voxl) (this Mac's screen in a browser)
on its own Tailscale address, e.g. `https://voxl-<mac>.<tailnet>.ts.net`. Sign-in is by Tailscale identity (default), voxl's password, or both.

## Install

Needs macOS on Apple silicon, the Xcode command line tools, Homebrew, and a Tailscale account. The Tailscale app is not needed: the
service is its own tailnet node (tsnet).

```sh
brew install x264 opus pkgconf esbuild rust go
git clone https://github.com/tembo/voxl && cargo install --locked --path voxl --root ~/.local   # voxl in ~/.local/bin
git clone https://github.com/johnoscott/voxl-macos-menubar-tailscale && cd voxl-macos-menubar-tailscale
make install
```

Then open the menu bar icon → *Settings…* → *Tailscale* → *Connect* and sign in to approve the new node (or open the login URL from `curl --unix-socket ~/Library/Application\ Support/voxl-control/control.sock http://x/state` on any device), and on first start allow voxl
**Screen Recording** and **Accessibility** in System Settings (on the Mac's own screen). The node is named `voxl-<this Mac's short name>`
unless you change it. Signing uses the first *Developer ID Application* identity in your keychain, else ad-hoc; set `SIGN_ID` in
`Makefile.config` to choose.

## Viewing other Macs

The app is also a viewer. Menu bar → *Connect to* lists the other voxl Macs on the tailnet (nodes named `voxl-…`, from the service's
`/peers`); *Other Address…* takes a short name (`voxl-m1b`), a full name, or an `https://` address. Each connection is a WebKit window
the app owns, and they open as **native tabs** (⌘T or the tab bar's + adds one; ⌘N a new window; the Window menu merges, moves and
shows all tabs). The toolbar's grid button (⇧⌘O) opens **All Connections**: a picture of each open connection, refreshed only when
that screen changes (voxl's `/wait`, at most one a second, only while the window is open), a *Start voxl* button for one that is off,
and the voxl Macs not yet open. Click a picture to go to its tab.

- Windows load over this Mac's own Tailscale (the Tailscale app must be connected), so the other Mac sees this Mac's identity.
- Every open tab is a viewer and keeps that Mac's voxl from auto-stopping. Close the tab to let it stop.
- With *voxl password* sign-in on the other Mac, the window asks for it once per run (kept in memory only).
- While a window is open the app has a Dock icon and a main menu; it goes back to menu bar only when they close.
- `VoxlControl --open voxl-m1b [--open …] [--overview]` opens connections at launch. `VOXL_DEBUG=1` logs tab groups and the page's video state.

## How it fits together

```
phone --https--> voxl-tsnet (own tailnet node, port 443 only) --> 127.0.0.1:6901 voxl
                     |  /_voxl/ control page                         ^
menu bar app --private socket--> voxl-tsnet --launchctl--> voxl-start (zsh) --exec
```

| Folder | What |
|---|---|
| `daemon/` | `voxl-tsnet` (Go): config, launchd control, Tailscale node (tsnet), web control page, socket for the app |
| `app/` | Voxl Control (Swift, AppKit status item + SwiftUI settings) |

```sh
make test       # daemon tests, with the race detector
make agent      # build, install and reload the service (viewers are cut off for a moment)
make dev        # build the app into ~/Applications and reopen it
```

Draw the settings tabs to PNGs: `"build/Voxl Control.app/Contents/MacOS/VoxlControl" --snapshot <folder>`.

## Rules to keep

- **voxl is started by launchd through the zsh script `daemon/voxl-start`**, never by the service or the app. Started from the signed `voxl-tsnet`
  binary, macOS wanted Screen Recording for `voxl-tsnet` and voxl failed (tested 2026-11-25).
- **The control page needs three checks before any route:** right host, own Tailscale login (`WhoIs`, never tagged devices), and for POST the right
  `Origin` plus the `X-Voxl-Control` header. It offers Start, Stop, Restart and auto-stop only; every other setting is socket only.
- **Sign-in (`auth`): `tailscale` (default), `tailscale+password`, `password`.** A tailnet host name in a request proves nothing; `gate` asks `WhoIs` for
  every request, checks the host, and refuses other sites' pages and framing. **voxl's own login is never turned off:** in `tailscale` mode `voxl-start`
  makes a random secret at each start (`session-secret`, mode 600) and the service signs in to voxl with it. voxl's port can be reached around the service.
- Changing `auth` or the allowed logins disconnects viewers.
- **No `tailscale serve` mode and no userspace `tailscaled`:** identity could be forged, and loopback services exposed.
- **Secrets:** the voxl password is only in the Keychain (service `voxl`), the session secret in `voxl-control/session-secret`, the node key in `~/Library/Application Support/voxl-tsnet`. Neither belongs here.
- Extra flags can't override protected ones (voxl reads `_` as `-`, and the last flag wins). Keep `protectedFlags` in step with voxl upgrades.

## Files on the Mac

| File | What |
|---|---|
| `~/.local/bin/voxl-tsnet`, `~/.local/libexec/voxl-start` | Service and start script (the service writes the script at each start) |
| `~/Library/LaunchAgents/com.roundrect.voxl{,-tsnet}.plist` | LaunchAgents. The service rewrites voxl's |
| `~/Library/Application Support/voxl-control/` | `config.json`, `config.last-good.json`, `voxl-args`, `voxl-auth`, `running-args`, `running-auth`, `session-secret`, `runtime.json`, `control.sock` |
| `~/Library/Logs/voxl.log`, `voxl-tsnet.log` | Logs |

Not tested: logging out and in again through the app, a second person's login (unit test only), a reboot.
The default node name is `voxl-` plus the Mac's short host name (`defaultHostname` in `daemon/config.go`).
