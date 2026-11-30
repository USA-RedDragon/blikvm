# blikvmd

blikvmd is a KVM-over-IP daemon for the BliKVM v4 (MangoPi MCore, Allwinner H616). It replaces the vendor application. It is one static Go binary with no runtime dependencies.

## What it does

- Video: captures MJPEG from the HDMI capture chip (MacroSilicon MS2131, UVC) with native V4L2 mmap capture and sends the frames to browsers without re-encoding, as a multipart MJPEG stream and as single snapshots. The capture runs only while at least one viewer or snapshot request is active, and stops `video.idle-stop` after the last viewer leaves. Identical consecutive frames can be dropped to save bandwidth.
- Audio: captures the HDMI audio from the capture chip's USB audio interface (48 kHz stereo) with alsa-lib, encodes it to Opus, and sends it to browsers that turn audio on. See [Audio](#audio).
- H.264 video: in addition to MJPEG (the "full quality" mode), blikvmd can encode the captured frames to H.264 with the H616 video engine and send them over a WebSocket for WebCodecs or over WebRTC. See [H.264 video](#h264-video).
- Keyboard and mouse: creates a USB gadget through configfs with a boot keyboard, an absolute mouse, an optional relative mouse, and a mass storage function. The browser sends input over a WebSocket. Keys are mapped from `KeyboardEvent.code` to HID usages, so the result does not depend on the browser's keyboard layout. The host's Num, Caps and Scroll Lock LEDs are shown in the UI. On a phone or tablet the picture works as a trackpad or as a direct touch screen, and the phone keyboard types into the host, with a row of the keys it lacks (Esc, Ctrl, arrows, F1 to F12 and more). Text can be typed into the host as keystrokes for the keyboard layout that the host uses (see [Paste](#paste)). A key press, click or paste wakes a host that suspended USB (see [Remote wakeup](#remote-wakeup)).
- Virtual media: stores images in a data directory. Upload, list, delete, and attach an image as a read-only CD-ROM or as a disk (read-only or read-write). Eject.
- ATX: short press and long press of the power button, reset, and the power and disk LED state. The UI asks for confirmation before each press, and the API refuses requests without `"confirm": true`.
- Front screen: shows host name, IP address, CPU temperature, uptime, load, memory, number of stream viewers, USB state, and the host power LED on the 240x240 panel. While no password is set it shows the setup view instead: the URL to open and the setup code, with a bar that shrinks until the code changes.
- Front buttons. The upper button (KEY_DISPLAYTOGGLE) turns the screen on and off; in the setup view the screen comes back on after 30 seconds or when the code changes. A short press of the lower button (KEY_INFO) shows the IPv4 address and a QR code of the web UI URL for 10 seconds. Holding the lower button for 0.5 seconds shows "Hold to reboot" with a bar that fills over 5 seconds; releasing early cancels. When the bar is full, "Rebooting in 5" counts down, and either button cancels. Then blikvmd writes `reboot` to the FIFO `screen.reboot-request` (default `/run/blikvm/reboot`), which the root helper `blikvm-reboot` reads before it runs `/sbin/reboot`; this lets blikvmd run without root. If that FIFO does not exist, blikvmd runs `screen.reboot-command` instead (default `/sbin/reboot`, which stops the services cleanly). `screen.reboot: dry-run` shows the views without rebooting, and `disabled` turns the gesture off. The screen turns on for these views even if it was switched off.

The fan, buzzer and activity LED are handled by kernel drivers. blikvmd does not touch them.

## Build

The top level `build.sh` builds blikvmd with the rest of the stack and copies `out/blikvmd`. To build only blikvmd:

```sh
docker build -t blikvmd blikvmd
docker run --rm -v "$PWD/out:/out" blikvmd
```

The Docker build links libopus 1.6.1 (built from the release tarball, checked by SHA-256, with its NEON code for the Cortex-A53) and alsa-lib 1.2.16.1 (built from the release tarball, checked by SHA-256, with the PCM and control interfaces only and without libdl) statically through cgo. It cross-compiles with clang and lld against an arm64 Alpine musl sysroot that the build machine's apk installs, so nothing runs under emulation. The result is still one static binary.

Or with a local Go toolchain:

```sh
cd blikvmd
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o blikvmd .
go test ./...
```

`main.go` only builds the commands from `cmd/` (cobra) with the configuration loader from `internal/config` ([configulator](https://github.com/USA-RedDragon/configulator) v2, YAML through goccy/go-yaml) and runs them; `-ldflags "-X main.version=... -X main.commit=..."` sets the version. `internal/server` builds the daemon from the configuration, and `internal/system` holds the root-side commands. After a change to the `Config` struct, run `go generate ./internal/config`: it writes `config_configulator.go` and `override.example.yaml`.

A `CGO_ENABLED=0` build uses gopus, a pure Go Opus encoder, instead of libopus. It gives the same quality but takes about 1.8 times the CPU time on the H616 (10.6% of a core instead of 6.0% at the default settings), so use it for development only; the log line `audio enabled` names the encoder. A `CGO_ENABLED=0` build has no alsa-lib, so it cannot open the audio capture: the audio status shows the error. With cgo on a PC, the tests use the system libopus and alsa-lib (`pkg-config opus alsa`).

The tests run on any Linux PC. Hardware is behind interfaces with fakes in the tests.

## Run

```sh
blikvmd serve                  # run the daemon (the default command)
blikvmd probe                  # list capture devices and their MJPEG modes
blikvmd atx-release            # drive the ATX button lines low and exit
blikvmd gadget-up --owner blikvmd  # as root: create and bind the USB gadget for a non-root daemon
blikvmd gadget-down            # as root: remove the USB gadget
blikvmd helper                 # as root: the settings helper on /run/blikvm/helper.sock
blikvmd system boot            # as root: apply the saved settings at boot
blikvmd system import-keys F   # as root: add the SSH keys in F to the admin keys
blikvmd version
```

`blikvmd --help` and `blikvmd <command> --help` list the commands and flags. Every configuration key is also a flag (`--video.fps 20`) and an environment variable (`BLIKVMD_VIDEO_FPS=20`), see [Configuration](#configuration). Logs go to stderr as text from [tint](https://github.com/lmittmann/tint), at the level of `log-level`. They have color only on a terminal and never when `NO_COLOR` is set to a value that is not empty (see https://no-color.org). The init scripts set `NO_COLOR=1`.

### First-run setup

The web password is the Linux password of the admin account (user `admin` by default, `/etc/blikvm/admin-user`). blikvmd cannot read `/etc/shadow`; the root settings helper checks the password with `unix_chkpwd` and hashes new ones with `cryptpw` (see the rootfs README). Login accepts only the admin user.

While the admin password is locked, the web UI shows a setup page instead of the login page, and every other API call returns 503. blikvmd creates a 5-character setup code in memory at start, shows it on the front screen and logs it at WARN level. The code is never sent over HTTP and never written to disk. It is replaced every 3 minutes (the previous code still works for 30 seconds) and after 5 wrong codes. Enter it on the setup page with the admin user name and a password of at least 8 characters; the helper sets it only while the account has no password, and the setup endpoint returns 404 from then on.

The code uses 23 symbols without look-alikes (no 0/O, 1/I/L, 2/Z, 5/S, 8/B, U/V), and case, spaces and dashes do not matter. 23^5 is 6,436,343 codes. Wrong codes are limited for all clients together, because an attacker on the LAN can change IP addresses: at most one attempt every 2 seconds, and after 5 wrong codes the code is replaced and attempts pause for 1 minute, doubling up to 30 minutes. So each code gets at most 5 guesses, a chance of about 1 in 1.3 million, and an attacker gets at most about 240 guesses a day. Per client IP the login limits apply as well. Set the password soon after the first boot.

To change the password outside the web UI, run `sudo passwd admin` on the box.

If blikvmd is killed (SIGKILL, out of memory, a crash) during a button press, the kernel keeps the GPIO line at its last level, so the host would see the button held. blikvmd drives both lines low when it starts, and `blikvmd atx-release` does the same without starting the daemon. Run it from the service manager after the daemon stops, for example `stop_post() { blikvmd atx-release; }` in an OpenRC service, and give the daemon a low OOM score. In the same way, if blikvmd dies after it took over another gadget, it does not rebind that gadget; the next start removes the stale blikvmd gadget.

blikvmd must run as root: it writes configfs, the GPIO character device, the framebuffer, and the backlight, and it listens on port 443.

## Configuration

Users change settings in the web UI. There is no configuration file to edit: the defaults are built into blikvmd, and the Settings page stores its changes in `/data/system/settings.yaml` through the root helper.

blikvmd builds its configuration from these layers. Each one overrides the ones before it:

1. The built-in defaults (the `default` tags in `internal/config/config.go`).
2. The override file, a tool for development and tests: `/data/system/blikvmd-override.yaml` if it exists, or the file given with `--config <path>` (which must exist). It is YAML with the same keys as the defaults. `override.example.yaml` lists every key with its default and an explanation; `go generate ./internal/config` writes it.
3. Environment variables: `BLIKVMD_` and the key in capitals with `_` for `.` and `-`, for example `BLIKVMD_VIDEO_H264_FRAME_TRANSFER=12ms`.
4. Flags: `--` and the key, for example `--video.h264.frame-transfer 12ms`.
5. The device and advanced settings from the web UI, in `/data/system/settings.yaml`.

The web UI comes last so that a change a user makes always takes effect, and its "Default" choice means the value of the layers below it. The override file, the environment and the flags set the values that the web UI does not offer, and the starting values of the ones it does. The override file lives in `/data/system`, which only root can write, because `gadget-up` and `gadget-down` read it as root.

Unknown keys and values of the wrong type are errors in every file: blikvmd names the key, line and column. An error in the override file stops blikvmd. An error in `settings.yaml` is logged at ERROR level (`ignoring the saved device and advanced settings; using the defaults for them`) and blikvmd starts with the layers below it.

Durations are written like `500ms`, `3s` or `12h`. USB IDs are numbers; YAML also takes hex such as `0x1d6b`, environment variables and flags take decimal only.

Important keys:

| Key | Default | Meaning |
| --- | --- | --- |
| `log-level` | `info` | `debug`, `info`, `warn` or `error` |
| `data-dir` | `/var/lib/blikvmd` | State directory |
| `server.listen` | `:443` | HTTPS listen address |
| `server.http-redirect` | `:80` | Plain HTTP address that only redirects to HTTPS; empty turns it off |
| `tls.cert`, `tls.key` | empty | PEM certificate and key. Empty means self-signed |
| `video.width`, `video.height` | 1920, 1080 | Capture size |
| `video.capture-fps` | 0 | Rate asked of the device; 0 is the highest it offers at the size (50 at 1080p). A frame takes about one capture period to cross USB, so a faster capture means fresher frames |
| `video.fps` | 30 | Most frames a second sent to a viewer; the newest frame is sent at each slot. 0 sends as many as the viewer's connection carries |
| `video.drop-same-frames` | 30 | Drop up to N identical frames in a row; 0 sends all |
| `video.jpeg-quality` | true | Raise and lower the capture chip's JPEG quality to what the MJPEG viewers' links carry. See [JPEG quality](#jpeg-quality) |
| `video.h264.enabled` | true | Offer H.264 next to MJPEG |
| `video.h264.engine` | `ve` | `ve` (H616 video engine) or `soft` (software stand-in for development) |
| `video.h264.profile` | `main` | `main` (CABAC) or `baseline` (Constrained Baseline, CAVLC) |
| `video.h264.preset` | `default` | Preset of a viewer that does not ask for one |
| `video.h264.presets` | `default` 0, `low` 8000, `high` 20000 | Bit rate ceilings in kbit/s; 0 means `max-bitrate`. Keys in the override file are added to these |
| `video.h264.start-bitrate` | 20000 | Where a new viewer's link estimate starts, in kbit/s |
| `video.h264.frame-transfer` | `8ms` | Latency guard: one frame takes at most this long on the measured link; `0s` turns it off |
| `video.h264.min-bitrate`, `max-bitrate` | 500, 50000 | Bit rate bounds in kbit/s |
| `video.h264.buffer` | `500ms` | Bucket size of the rate control |
| `video.h264.idr-interval` | `0s` | Periodic IDR frames; 0 sends them only on join and loss |
| `video.webrtc.enabled` | true | Offer WebRTC |
| `video.webrtc.udp-port` | 0 | One UDP port for all WebRTC sessions; 0 uses random ports |
| `audio.enabled` | true | Offer HDMI audio |
| `audio.device` | `auto` | The sound card with USB ID `audio.usb-id` (`345f:2131`), or a PCM node such as `/dev/snd/pcmC1D0c` |
| `audio.bitrate`, `low-bitrate` | 128, 48 | Opus bit rate in kbit/s; `low-bitrate` for viewers on the `low` preset |
| `audio.frame` | `10ms` | Duration of one packet (2.5ms, 5ms, 10ms or 20ms) |
| `audio.complexity` | 10 | Opus encoder complexity, 0 to 10 |
| `hid.relative-mouse` | false | Add a relative mouse (uses the fourth IN endpoint) |
| `hid.takeover` | true | Unbind another gadget from the UDC at start and rebind it at exit |
| `hid.paste-layout` | `us` | Keyboard layout of the host, used to type pasted text. The paste dialog can choose another one |
| `hid.remote-wakeup` | true | Declare USB remote wakeup and wake a sleeping host on input |
| `atx.mode` | `enabled` | `enabled`, `dry-run` or `disabled` |
| `screen.rotation` | 270 | Clockwise rotation of the panel image |
| `screen.timeout`, `screen.brightness`, `screen.start-on` | `0s`, 100, true | Front screen off after this long without a button press, backlight percent, on at start |

The web UI sets these keys for `serve`, `gadget-up`, `gadget-down` and `atx-release`:

| Settings section | Field in `settings.yaml` | Key |
| --- | --- | --- |
| Device | `device.screen_timeout` (seconds), `screen_brightness`, `screen_on` | `screen.timeout`, `screen.brightness`, `screen.start-on` |
| Device | `device.relative_mouse`, `vendor_id`, `product_id`, `paste_layout`, `remote_wakeup` | `hid.relative-mouse`, `hid.vendor-id`, `hid.product-id`, `hid.paste-layout`, `hid.remote-wakeup` |
| Device | `device.atx` | `atx.mode` |
| Device | `device.audio_enabled`, `audio_bitrate` | `audio.enabled`, `audio.bitrate` (and `audio.low-bitrate` is lowered to it if it is higher) |
| Advanced | `advanced.audio_complexity` | `audio.complexity` |
| Advanced | `advanced.frame_transfer_ms` | `video.h264.frame-transfer` |
| Advanced | `advanced.capture_fps` | `video.capture-fps` |
| Advanced | `advanced.https_port`, `http_port` (0 is off) | the port of `server.listen` and `server.http-redirect` |
| Advanced | `advanced.webrtc_udp_port` | `video.webrtc.udp-port` |

The top-bar speaker button turns audio on and off for one browser; `audio_enabled` turns the feature off for everyone.

### State directory

```
/var/lib/blikvmd/
  sessions.yaml   login sessions (token hashes only), mode 0600
  tls/cert.pem    self-signed certificate, created on first start
  tls/key.pem     its private key, mode 0600
  tls/custom/     certificate and key uploaded in Settings (used instead of the self-signed one)
  update/         an update bundle while it is uploaded
  msd/            disk images (msd.dir)
```

To use your own certificate, upload it in Settings > Security (blikvmd checks that it parses, matches the key, has not expired and, if it names extended key usages, is for TLS servers; it warns when it expires within 30 days; new connections use it at once), or set `tls.cert` and `tls.key`, which win over an upload. To get a new self-signed certificate, delete `tls/` and restart. The SHA-256 fingerprint of the certificate is logged at start so you can check it in the browser.

## Running without root

Run as root, `serve` creates the USB gadget at start and removes it at exit. Run as any other user, it attaches to a gadget that `blikvmd gadget-up --owner <user>` created as root, and leaves it in place at exit. `gadget-up` may run after `serve` starts (the BliKVM root filesystem runs it after blikvmd, in `blikvmd-gadget`): `serve` tries to attach again every 250 ms for up to 20 seconds. `gadget-up` binds the gadget and gives the user the `/dev/hidg*` nodes, the mass storage `file`, `cdrom`, `ro` and `forced_eject` attributes, and (with `hid.remote-wakeup`) the UDC attribute `/sys/class/udc/<udc>/srp` that signals remote wakeup. The other devices (`/dev/video*`, `/dev/snd/pcmC*D*c` and `/dev/snd/controlC*`, `/dev/fb0`, the gpio-keys input device, `/dev/gpiochip*` and the backlight attributes) and the state directory must also be accessible to that user; the BliKVM root filesystem does this in its `blikvmd-prepare` service, before blikvmd starts. The only capability `serve` needs is `CAP_NET_BIND_SERVICE` for ports 80 and 443. When root runs `passwd`, the passwd file gets the owner of the state directory.

## USB gadget

The musb controller has 4 IN endpoints. blikvmd uses:

| Function | IN | OUT | Notes |
| --- | --- | --- | --- |
| `hid.keyboard` | 1 | 0 | Boot keyboard, 8 byte report. LED output reports come through SET_REPORT on EP0 (`no_out_endpoint`) |
| `hid.mouse` | 1 | 0 | Absolute, 8 buttons, X/Y 0..32767, wheel, horizontal pan, 7 byte report |
| `hid.mouse_rel` | 1 | 0 | Optional. Relative, 8 buttons, int8 X/Y, wheel, pan, 5 byte report |
| `mass_storage.disk` | 1 | 1 | One removable LUN |

The serial number is derived from the SoC ID (`/sys/bus/nvmem/devices/sunxi-sid0/nvmem`), so it is stable per board. The gadget is created at start and removed at stop. If another gadget (for example the vendor's `g1`) holds the controller and `hid.takeover` is true, blikvmd unbinds it, and binds it again when blikvmd stops.

### Remote wakeup

With `hid.remote-wakeup` (the default) the configuration descriptor has the remote wakeup bit (`bmAttributes` 0xa0). A host that allows the device to wake it (Linux does this for keyboards by default; on Windows it is "Allow this device to wake the computer" in the Device Manager, and the firmware may need USB wake from S3 enabled) sends SET_FEATURE(DEVICE_REMOTE_WAKEUP) before it suspends the bus.

- blikvmd watches `/sys/class/udc/<udc>/state`. The musb driver of Linux 7.3 does not set the state to `suspended` when the host suspends the bus; the kernel patch `0026-usb-musb-report-bus-suspend-in-the-gadget-state.patch` adds that, and leaves suspend after musb signaled remote wakeup.
- While the host is asleep, the endpoints keep reports back (only the newest report of each endpoint is kept, because each report carries the full state). The first key press, mouse button press, wheel turn or paste writes `1` to `/sys/class/udc/<udc>/srp`. That calls `usb_gadget_wakeup()`, and musb drives resume signaling (POWER.RESUME for 2 ms) if the host enabled remote wakeup. Pointer motion alone does not wake the host.
- The reports are written when the bus has been out of suspend for 50 ms, and keep their order (up to 16 per endpoint). If the host does not resume within 15 seconds, the wakeup fails, the keys and buttons are released, and the status says why. The next key press tries again.
- After the signal the bus leaves suspend for a moment even when the host stays asleep (for example when its firmware does not wake from USB). A report written in that moment waits in the controller and reaches the host when it wakes for another reason; the 50 ms wait is there to avoid that, but it depends on the controller reporting the next suspend.
- Without the kernel patch, a keyboard report that does not reach the host within 200 ms after a key press also starts a wakeup. musb signals resume only when the controller saw the bus suspend and the host enabled remote wakeup, so this does nothing on an active bus. Only the keyboard counts, because a host may not poll the mouse (Linux opens a mouse only while a program reads it).

`serve` listens before it opens the hardware: the USB gadget (HID and mass storage), ATX, the front screen and its buttons start behind the web UI. Until then `/api/status` lists them in `startup` as `{"name":"usb","state":"starting"}` (names `usb`, `msd`, `atx`, `screen`, `buttons`; states `starting`, `ready`, `unavailable` with an `error`), the UI shows a "starting: ..." chip, and the HID, mass storage and ATX calls return 503 instead of 404. Video, H.264 and audio open their devices only when a viewer arrives, so they are not in the list. The log line `hardware started` gives the time it took.

`/api/status` has `hid.bus`: `state` (the UDC state), `host_asleep`, `stalled` (reports do not reach the host although the state is not `suspended`), `remote_wakeup`, `wake` (`waking`, `woke` or `failed`), `wake_error` and `wake_at`. The UI shows "host asleep", "waking host..." and "wake failed" in the USB chip.

## HTTP endpoints

All endpoints are HTTPS. Everything under `/api/` except `/api/login` needs a session cookie. blikvmd refuses cross-origin requests that change state (Go's `http.CrossOriginProtection`: it checks `Sec-Fetch-Site`, or `Origin` against `Host` in older browsers), and WebSocket upgrades whose `Origin` is not the server's host. The session cookie is `SameSite=Strict`.

| Method and path | Purpose |
| --- | --- |
| `GET /` | Web UI (static, embedded) |
| `POST /api/login` | `{"user","password"}`. Sets the session cookie, returns `{"user"}` |
| `POST /api/logout` | Ends the session |
| `GET /api/session` | Returns `{"user","version"}` |
| `GET /api/status` | Device, video, USB, LED, media and ATX state |
| `GET /api/stream.mjpeg` | `multipart/x-mixed-replace` MJPEG stream |
| `GET /api/snapshot.jpg` | One JPEG frame |
| `GET /api/ws` | WebSocket for keyboard and mouse input. Sends status every second and LED changes at once |
| `GET /api/video/ws` | WebSocket for H.264 video (WebCodecs) and WebRTC signaling. See [H.264 video](#h264-video) |
| `GET /api/audio/ws` | WebSocket for audio. See [Audio](#audio) |
| `GET /api/hid/layouts` | `{"default","layouts":[{"id","name"}]}`, the target layouts for paste |
| `POST /api/hid/paste` | `{"text","layout","skip_unsupported"}`. Types the text in the background. See [Paste](#paste) |
| `POST /api/hid/paste/cancel` | Stops a running paste |
| `POST /api/hid/release` | Releases all keys and buttons |
| `POST /api/atx/{power,power-long,reset}` | `{"confirm":true}` presses the button |
| `GET /api/msd` | Images, attached image, free space |
| `PUT /api/msd/images/{name}` | Upload; the body is the image |
| `DELETE /api/msd/images/{name}` | Delete an image that is not attached |
| `POST /api/msd/attach` | `{"name","mode","read_only"}`, mode is `cdrom` or `disk` |
| `POST /api/msd/eject` | Eject |
| `GET /api/settings` | Settings, SSH keys, region list, certificate info, a pending network change |
| `PUT /api/settings/network` | `{"network":{hostname,mode,address,prefix,gateway,dns,ntp},"timeout"}`; applied at once, reverted unless confirmed |
| `POST /api/settings/network/confirm`, `.../revert` | Keep (only on a connection opened after the change) or undo a pending change |
| `PUT /api/settings/wifi` | `{"wifi":{enabled,ssid,security,hidden},"passphrase"}`; leave out `passphrase` to keep it |
| `PUT /api/settings/region` | `{"region"}` |
| `PUT /api/settings/device` | `{"device":{screen_timeout,screen_brightness,screen_on,relative_mouse,vendor_id,product_id,atx}}`; restarts blikvmd |
| `PUT /api/settings/ssh` | `{"ssh":{disabled,password_login},"current_password"}` |
| `POST /api/settings/ssh/keys`, `.../keys/remove` | `{"key"}` or `{"fingerprint"}`, with `current_password` |
| `POST /api/settings/password` | `{"current_password","new_password","confirm"}`; sets a new session cookie, other sessions end |
| `PUT /api/settings/tls`, `POST /api/settings/tls/reset` | `{"cert","key","current_password"}` (PEM), or back to self-signed |
| `PUT /api/system/update` | Body: the update tar; `X-Current-Password` (base64); installs into the spare slot and reboots |
| `GET /api/system/update` | Install state |
| `POST /api/system/{reboot,poweroff}` | `{"confirm":true}` |
| `POST /api/system/factory-reset` | `{"confirm":"RESET","current_password"}` |

WebSocket messages from the browser are JSON objects with a type `t`: `k` (key, `c` = `KeyboardEvent.code`, `d` = down), `m` (absolute move, `x`, `y` in 0..32767), `b` (absolute buttons bitmask), `w` (wheel, `dy` positive is up, `dx`), `r` (relative move `dx`, `dy` with buttons `b`), `text` (text from a phone keyboard, `s` of up to 64 characters, typed for the target layout `layout` like a paste, on top of the keys that are held), `release`. When the WebSocket closes, all keys and buttons are released.

### Paste

Paste turns each character into the keys that type it on the host's keyboard layout: a key with Shift, AltGr (right Alt) or both, or a dead key and then the base key (for example `´` then `e` for `é` on a German layout, `^` then space for `^`). Live typing is not affected: it sends the physical keys.

The layout is `layout` in the request, else `hid.paste-layout`. The paste dialog lists the layouts from `/api/hid/layouts` and remembers the choice in the browser. Layouts: `us`, `us-intl`, `uk`, `de`, `de-ch`, `fr`, `fr-ch`, `be`, `it`, `es`, `pt`, `br` (ABNT2), `se`, `no`, `dk`, `fi`, `nl`, `pl`, `cz`, `hu`, `ru`, `jp` (106 keys, no kana), `dvorak`, `colemak`.

If the layout cannot type some characters of the text, the request fails with 422 and `{"error","layout","unsupported":[...]}`, and nothing is typed. With `"skip_unsupported": true` the rest of the text is typed and the response lists the skipped characters in `skipped`. The `ru` layout has no Latin letters; choose `us` for Latin text on a host that switches between Russian and English.

The tables in `internal/hid/layouts_gen.go` are generated by `internal/hid/layoutgen` (`go generate ./internal/hid`) from xkeyboard-config 2.48 and the en_US.UTF-8 Compose file of libX11 1.8.13 (dead key sequences), read from the Arch Linux packages of those releases with pinned SHA-256 hashes. The generator needs `xkbcli` (libxkbcommon 1.10 or newer) and `tar` with zstd. It asks `xkbcli how-to-type` how to type each character from U+0020 to U+052F, U+1E00 to U+1EFF and U+2000 to U+22FF on the main key block. When there are several ways, it takes a key with no modifier or Shift, then a dead key sequence without AltGr, then AltGr, then a dead key sequence with AltGr; then keys that the layout defines over keys inherited from the generic XKB `latin` symbols; then fewer modifiers. The tables follow the XKB (Linux) version of each layout. The Windows and macOS versions of a layout can differ, mostly on AltGr keys. Caps Lock on the host inverts letters; turn it off before a paste.

## JPEG quality

The capture chip (MacroSilicon MS2131) has no quality setting, but its JPEG encoder quantizes with two tables (luma and chroma, 64 entries each in zigzag order, the same bytes as the frame's DQT segment) that the firmware loads into a table port at start. The port sits in the chip's XDATA RAM at 0xF826 (index) and 0xF827 (data) and can be written over the chip's HID interface (feature report command 0xB6, one byte per report). blikvmd writes only these two addresses, never the chip's flash or EEPROM, which have their own commands. A write of all 128 entries takes about 1 s and changes the frames at once.

The stock tables are the libjpeg quality 75 luma table and a chroma table whose DC entry is 1 and whose AC entries are the quality 75 ones moved up one place (a firmware quirk; the MS2130 firmware has the same bytes in its table ROM). Written tables stay until the chip loses power: capture stop and start, a USB reset, a reboot of the box, HDMI signal loss and a change of the source's resolution all keep them. The chip ignores writes to the port while it does not capture, so blikvmd writes only while frames arrive, and reads the tables back from the DQT of every frame.

While at least one MJPEG viewer watches, blikvmd picks a quality of 60, 65, 70, 75, 80, 85 or 90 (libjpeg scaling of the ITU-T T.81 Annex K tables) from:

- the frame size: the 90th percentile of the last 3 s, converted to the size at the stock tables with fixed factors (60: 0.77, 65: 0.85, 70: 0.9, 75: 0.95, 80: 1.07, 85: 1.27, 90: 1.5, from 1080p screens encoded at the chip's 4:2:2), and the largest frame of the last 10 s;
- the link rate of the slowest MJPEG viewer: while a frame drains from the socket, blikvmd polls the kernel's count of segments the viewer has received (`tcpi_delivered` of `TCP_INFO`, which includes SACKed ones) every millisecond, and that rate is the rate of the narrowest link on the path. The median of the samples of the last 1.5 s counts, or of the last 5 samples of the last 10 s when a still picture sends fewer. A frame that is acknowledged too fast to time only gives a lower bound, which can raise the quality but not lower it. (The kernel's own `tcpi_delivery_rate` does not fall for a stream that pauses between frames.)

The budget of a frame is 60% of the link rate at `video.fps`. blikvmd steps up one quality when the predicted frame of the next step fits 80% of the budget and the last change is 2 s old. It steps down at once, to the highest quality whose frame fits 85% of the budget, when the current frames are over it. A step down within 10 s of a step up holds the next step up for 8 s, then twice as long after each further revert up to 60 s; the hold resets after 60 s without one. A predicted frame may not exceed 512 KiB, and a frame over 640 KiB takes the quality down to 75 or less at once: near 1 MiB the chip's encoder hangs until a power cycle. If the capture runs below the frame rate the viewers need (larger frames take longer over USB), the quality goes one step down and stays below the step for 60 s. 10 s after the last MJPEG viewer leaves, the chip goes back to the stock tables, at once if the capture still runs (for H.264 viewers or a snapshot), else when it next starts without an MJPEG viewer. H.264 viewers do not count. When blikvmd stops it writes the stock tables if the capture still runs; otherwise the chip keeps the last tables until the next blikvmd puts them back or the box loses power.

If writing the tables fails, or the frames do not show the written tables after two tries, blikvmd writes the stock tables and turns the control off until it restarts; while frames still show other tables it tries the stock tables up to 3 more times. The root settings helper does the writes (operation `jpeg-tables`, quality 0 for stock or 50 to 90); blikvmd itself has no access to the chip's HID interface. `/api/status` shows the state in `video.jpeg`: `quality` (0 is the stock tables, -2 tables blikvmd did not write), `target`, `reason`, `link_bps`, `budget`, `frame_p90`, `writes` and `disabled`.

## H.264 video

The encoder subscribes to the capture only while at least one H.264 viewer is connected, and stops `video.idle-stop` after the last one leaves. MJPEG viewers are not affected, and both modes can run at the same time. All H.264 viewers share one encoder: the encoder uses the lowest link estimate of all viewers, within `min-bitrate` and `max-bitrate`.

### Link adaptation

Each viewer has a link estimate that sets the bit rate, the way video calls work: it rises while the link carries more without delay, and falls quickly when queuing delay or loss appears.

- The preset is the ceiling. `default` goes up to `max-bitrate` (50 Mbit/s, level 4.1), `low` stops at 8 Mbit/s and `high` at 20 Mbit/s. The estimate starts at the viewer's last estimate (kept 10 minutes per client address and user) or at `start-bitrate`, but never above the ceiling.
- Latency guard: a frame of the bit rate divided by the frame rate takes that bit rate over the link rate times one frame interval to arrive, so a higher rate makes every frame later. The estimate stays below `frame-transfer` (8 ms) times the frame rate times the measured link rate: 24% of the link at 30 fps, about 19 Mbit/s on a link that measures 80 Mbit/s. On the board at 48 Mbit/s each frame took about 17 ms on the 83 Mbit/s link.
- Both transports get receiver feedback with arrival times (see the protocols below). From it blikvmd measures the standing queue (the delay ahead of a frame, above the smallest delay seen in the last 30 s) and the link rate (bytes of a frame over the time its data took to arrive). Only frames of 8 KB or more give a link-rate sample, because the receiver's own handling delay makes small frames look slow. A reading expires 2 s after its last sample, and the cap and the latency guard ignore a reading below half a rate that the link carried without a queue since the last cut. The board's clock and the browser's run at slightly different rates (ntpd slews a clock by up to 500 ppm), which makes the delay drift with no queue: 300 ppm would read as a steady 9 ms queue against the smallest delay of 30 s ago. blikvmd takes the smallest delay of every 5 s over the last 2 minutes, estimates the drift as the median slope between them, and removes it before it takes the base; a queue that comes and goes within about 40 s does not move the estimate. The debug overlay shows the drift as `clock drift`.
- Up: the estimate jumps to 90% of the measured link rate, never goes above 95% of it, and otherwise grows by 15% per second, or 5% per second near the rate where congestion was last seen. When the estimate is below half the highest rate carried without a queue in the last 60 s and the last cut is 3 s old, it grows by 50% per second, so it recovers soon after a deep dip. It grows only while the encoder fills the estimate; while the picture rests, the estimate holds.
- Down: a standing queue of 10 ms or more, more than 10% loss, or data piling up at the sender cuts the estimate, deeply enough to drain the queue in about a second (but not below half the measured link rate), at most every 500 ms, and holds it for a second.
- Without feedback (a client that does not send it) the estimate stays at its start and only falls on sender backlog.
- No frame is planned larger than 100 ms at the target rate, and after a large frame the next frames are smaller until the debt is repaid. A key frame on a link that runs at the bit rate still delays the next frames once, by up to about 80 ms in the simulation; feedback for the 100 ms after a key frame has drained does not count as a queue.

Measured with real TCP and UDP through a netem-shaped loopback link (8 Mbit/s, 5 ms one-way delay, 300 packet queue, 4 Mbit/s from 15 s to 25 s), see `TestWebSocketLink` and `TestWebRTCLink`; the numbers are in the test logs. The target there is a standing queue below 30 ms outside the first seconds after a step.

Measured on the BliKVM v4 (1080p, busy screen, 100 Mbit/s LAN, headless Chrome, default preset): the link measured 74 to 88 Mbit/s and the latency guard held the rate at 18 to 21 Mbit/s, QP 15 to 24 (QP 35 to 36 at a fixed 8 Mbit/s). Capture to display was 75 ms with WebCodecs and 84 ms with WebRTC, against 60 ms for MJPEG on the same screen. Of the H.264 path, the JPEG decode in the video engine took 13 to 15 ms and the encode 7.7 ms per frame.

`/api/status` (`video.h264`) and the `stats` message show, per viewer in `links`, the ceiling, the estimate, the reason for the last change (`reason`), the queue, the measured link rate and the sent rate (over the last second, like the encoder rate over the last 2 s); `limit` says what sets the encoder's rate.

### Encoder

The H616 video engine (`/dev/sun50i-ve`, kernel ABI version 1) decodes each JPEG frame into an NV12 surface in the kernel and encodes the surface to H.264. The CPU does not touch the pixels. blikvmd writes all headers itself (SPS, PPS, slice headers, from ITU-T H.264) and does the rate control. Each frame is one slice, I or P, with no B frames, and pic_order_cnt_type 2, so decoders output each picture at once. The VUI states full-range BT.601 YCbCr (as in the JPEG source) of sRGB pictures, and `max_num_reorder_frames` 0.

Rate control:

- A leaky bucket of `buffer` at the target rate caps bursts. The budget of a P frame shrinks as the bucket fills.
- The QP rises at once when a frame is larger than planned. If a frame is much too large, it is encoded again at a higher QP (the engine keeps the reference until a pass is sent).
- While the picture rests, each frame refines the previous one: the QP falls by up to 3 per frame down to `qp-min`, so still text becomes sharp. The design target is about one second at 8 Mbit/s (met in the rate control tests with a synthetic frame size model; not yet measured on the hardware). When the QP cannot fall more, blikvmd sends frames in which every macroblock is skipped (under 50 bytes at 1080p). It writes these frames itself, without the engine.
- An IDR frame is sent when a viewer joins, when a viewer asks for one (WebRTC PLI or FIR, or a `keyframe` message), and when a viewer's queue overflows. These requests are combined to at most one IDR frame per 500 ms. Periodic IDR frames are off unless `idr-interval` is set.

A viewer that cannot keep up loses frames up to the next IDR frame; the capture and the other viewers do not wait for it.

`engine = "soft"` is a software stand-in with the same interface. It codes every changed macroblock losslessly as I_PCM and every other one as P_Skip, so its bit rate is far above any preset. Use it only for development on small pictures.

### WebSocket protocol

Connect to `/api/video/ws` with the session cookie. The checks are the same as for `/api/ws`: a valid session and a same-origin request. The socket closes when the session ends. Text messages are JSON objects with a type `t`.

From the browser:

| Message | Meaning |
| --- | --- |
| `{"t":"webcodecs","preset":"high"}` | Start H.264 frames on this socket. `preset` is optional |
| `{"t":"offer","sdp":"...","preset":"high"}` | Start WebRTC with this offer (receive-only video) |
| `{"t":"candidate","candidate":{...}}` | A trickled ICE candidate (`RTCIceCandidateInit`) |
| `{"t":"preset","preset":"default"}` | Change the bit rate preset |
| `{"t":"keyframe"}` | Ask for an IDR frame, for example after a decoder error |
| `{"t":"fb","f":[[seq,header_us,data_us],...]}` | Arrival feedback, every 100 to 200 ms: for each frame since the last report, its sequence number and the receiver's clock in microseconds (any offset, for example `performance.timeOrigin + performance.now()` times 1000) when the header message and when the data message arrived |
| `{"t":"ping","id":N}` | Answered with `{"t":"pong","id":N,"server_us":...}` for clock offset |
| `{"t":"audio","on":true,"preset":"low"}` | Turn the WebRTC session's audio track on or off (`preset` optional); answered with `{"t":"audio","on":...}` |

From the server:

| Message | Meaning |
| --- | --- |
| `{"t":"hello","presets":{...},"preset":...,"profile":...,"webrtc":true,"audio":true,"header_len":40}` | First message. Presets are the ceilings in bit/s; `audio` says whether audio is offered |
| `{"t":"started","transport":"webcodecs","preset":...}` | Frames follow |
| `{"t":"config","format":"annexb","codec":"avc1.4D0029","width","height","coded_width","coded_height","avcc":"<base64>","id"}` | Before the first frame and when the stream changes |
| binary, binary | One frame: the header message, then the data message, see below |
| `{"t":"answer","sdp":"...","preset":...}` | The WebRTC answer, with all server candidates |
| `{"t":"closed"}` | The WebRTC session ended |
| `{"t":"stats","h264":{...},"link":{...},"audio_clock":{"rtp":N,"capture_us":N}}` | Encoder statistics, every second; `link` is this connection's own entry of `links`; `audio_clock` maps the WebRTC audio track's RTP timestamps to capture times |
| `{"t":"error","error":"..."}` | A request failed |

A frame is two binary messages: a 40-byte header, then the access unit as an Annex B byte stream (an IDR frame starts with SPS and PPS). They are separate so the browser can tell when the first and the last bytes of the frame arrived; take the time in `onmessage` of each and report it in `fb`. Use the `codec` string without a `description` in `VideoDecoder.configure()`, or convert to length-prefixed NAL units and use `avcc`. Header fields, big endian:

| Offset | Size | Field |
| --- | --- | --- |
| 0 | 1 | Version, 2 |
| 1 | 1 | Flags: bit 0 key frame (IDR), bit 1 skip frame (repeats the picture) |
| 2 | 1 | QP |
| 3 | 1 | Zero |
| 4 | 4 | Sequence number |
| 8 | 8 | Capture time, Unix microseconds, server clock (as `X-Capture-Time` of the MJPEG stream) |
| 16 | 8 | Send time, Unix microseconds, server clock |
| 24 | 8 | Time the frame was read from the capture device (as `X-Dequeue-Time`), or 0 |
| 32 | 8 | Time the encoder finished the frame, or 0 |

The server clock in these headers, in the MJPEG part headers, in `server_us` of every `pong`, in `audio_clock` and in the RTP timestamps is the wall clock when blikvmd started plus the monotonic time since then. A step of the wall clock (ntpd at boot, a manual `date`) therefore does not move it, so a step does not look like a queue on the link to the rate control. It can be off the wall clock by the size of such a step until blikvmd restarts; the page only compares it with itself and with `server_us`.

WebCodecs needs a secure context, which the HTTPS origin gives. A write that blocks for 100 ms, three frames waiting for the socket, or a queue overflow count as sender backlog.

### Browser

The picture menu in the top bar has three entries, kept in the browser's local storage:

- Auto (the default): MJPEG while the link carries it, H.264 when it cannot. The menu reads "Auto (sharpest)" or "Auto (saving bandwidth)".
- Sharpest picture: always MJPEG, the capture unchanged.
- Save bandwidth: always H.264.

Auto decides once a second (`ui/videoauto.js`, simulated in `testdata/videoauto_test.js`, which `TestVideoAutoJS` runs with node). On MJPEG a second counts as behind when fewer than 75% of the frames the board sends arrive (while it sends at least 6 a second), or when the time from sent to last byte is 250 ms above its lowest value of the last 30 s. Auto changes to H.264 when 5 of the last 8 seconds were behind.

On H.264 the link must carry 1.1 times what MJPEG needs: the 90th percentile over 60 s of `sent_bitrate` in `/api/status` `video.stats`, the rate of the frames the board sends to MJPEG viewers, which the board also reports while only the encoder reads the capture. Two measurements count. One is the stream's own measured link rate (the `link` field of the `stats` message) for 10 s in a row. The other is probes, because small H.264 frames (a still or simple screen) measure a link far below its rate: the browser downloads `/api/snapshot.jpg` and times it from the first to the last byte. A probe shares the path with the H.264 frames, so probes are small and rare. A round starts with the first 64 KB of the frame (a range request), which must reach half the needed rate and is aborted below a quarter of it. Then whole frames follow every 2 s, each after a 64 KB warm-up on the same connection so that it does not start in TCP slow start; three in a row must reach the needed rate, and each is aborted below half of it. A failed probe doubles the time to the next round (10 s, then 20 s, up to 240 s). No probe runs while the H.264 stream measures a link below 20% of the need and sends at least half of that rate. Over a link with a long round trip a probe can read low (TCP ramps up within each download); there Auto may return to MJPEG only on the H.264 measurement.

No change back comes earlier than 20 s after the last change. A return to MJPEG that fails within 90 s doubles that wait and the probe interval, up to 16 times, until a return holds for 10 minutes. A change starts the new stream next to the old one and stops the old one when the new one has shown its first frame, so the picture does not go blank.

H.264 plays with WebCodecs when `VideoDecoder.isConfigSupported()` accepts the stream's `codec` string, else with WebRTC. A transport that shows no picture is not used for 5 minutes. If neither plays, Auto stays on MJPEG and the debug overlay says why. With the debug overlay on, the Info panel also has menus to force the H.264 transport and to pick the preset.

The debug overlay (the button in the Info panel, kept in local storage, or `?debug` in the URL) shows the latency stages, the capture rates, the H.264 encoder (QP, JPEG decode, encode, waiting time) and each viewer's link estimate with the reason for its last change; the latency chip's tooltip shows the same. MJPEG and WebCodecs have the same stage breakdown, with the encode time for H.264; WebRTC shows capture to received, jitter buffer and decode, and display. The WebRTC client asks for a jitter buffer target of 0. To try the UI without a board, run `BLIKVMD_UI_DEMO=127.0.0.1:8443 go test -run TestUIDemo -timeout 0 ./internal/web/` and open http://127.0.0.1:8443/ (user admin, password demo-password); it uses a moving test picture and the software engine. The debug overlay also shows the video choice: what plays, why Auto chose it, the MJPEG frames that arrive, the delay above normal, the link rates and the MJPEG need. Add `BLIKVMD_UI_DEMO_PICTURE=busy` for a 960x540 picture with large JPEG frames (about 250 KB, 60 Mbit/s at 30 fps); `/demo/still?on=1` stops its motion and `?on=0` starts it again.

### WebRTC

The WebRTC session lives as long as the WebSocket that made it, so only a logged in user on the same origin can open one. blikvmd answers a receive-only video offer with one H.264 track (`packetization-mode=1`; the profile is chosen per browser, see below). Only host candidates are gathered (no STUN or TURN), mDNS is not used, and container and VPN interfaces are left out; a browser that hides its own address behind an mDNS name still connects, because blikvmd learns the peer address from the connectivity checks. Set `video.webrtc.udp-port` (or the WebRTC UDP port in Settings > Advanced) to use one fixed UDP port for all sessions, for example for a firewall rule.

PLI and FIR from the browser ask for an IDR frame. NACK retransmission is on. The RTP timestamp of a frame is its capture time in the server clock at 90 kHz (modulo 2^32), so a browser can read the capture time from `requestVideoFrameCallback` metadata (`rtpTimestamp`) for the latency readout. Link adaptation uses transport-wide congestion control feedback (`transport-cc`, which browsers send every 50 to 100 ms): blikvmd records when each packet left and reads when it arrived, which gives the standing queue, the loss and the link rate inside frames, the same signals as the WebSocket path. GCC is not used: on unpaced frame bursts its delay detector raises false alarms, and it does not see a queue that is full and no longer grows.

Each WebRTC viewer gets the best H.264 profile its browser offers with packetization mode 1, and the answer uses the browser's own `profile-level-id`:

| Browser | H.264 it offers | Stream it gets |
| --- | --- | --- |
| Chrome, Edge | Constrained Baseline, Baseline, Main (and High 4:4:4) | Main |
| Safari | High, Constrained Baseline | Main (a High decoder decodes Main) |
| Firefox with OpenH264 | Constrained Baseline | Constrained Baseline |
| Firefox without OpenH264 | none | refused: enable the OpenH264 plugin, or use WebCodecs or MJPEG |

With `profile = "main"`, a second encoder makes Constrained Baseline (CAVLC) for the viewers whose browser has no Main. It runs only while such a viewer is connected, in its own video engine session, and decodes each JPEG frame itself (a surface cannot be shared between sessions). While Main and Constrained Baseline viewers watch at the same time, the engine does two JPEG decodes and two encodes per frame (about 38 ms at 11.2 + 7.7 ms per stream) in 33 ms. The two encoders then take turns, one frame at a time, and each skips the frames it has no time for; nothing queues. In a model with those engine times (`TestTwoHubsShareTheEngine`), each stream ran at about 24 fps and capture to encoded took about 50 ms on average (about 19 ms with one stream), at most about 85 ms, without growing; the `fps` in the stats shows the lower rate. A cheaper second stream would copy the decoded surface into the second session (SURFACE_READ and SURFACE_WRITE, 3.1 MB each way at 1080p) instead of decoding the JPEG again; its cost has to be measured on the board. Offers with packetization mode 0 only are refused: that mode needs every slice to fit one packet, and the engine codes one slice per picture. With `profile = "baseline"` every viewer gets Constrained Baseline from one encoder.

## Audio

The MS2131 has a USB Audio Class 1.0 interface next to the video: 48 kHz, 2 channels, 16 bit, on a synchronous isochronous endpoint, so its sample clock is the board's USB clock. The kernel's `snd-usb-audio` driver (built in) gives it a PCM capture node; blikvmd finds the card by its USB ID (`/proc/asound/cardN/usbid`), preferring the one on the same USB device as the video, and turns on its capture switch if it is off. The capture runs only while at least one viewer has audio on, and stops `audio.idle-stop` (2 s) after the last one turns it off.

blikvmd reads the PCM with alsa-lib. It opens the card and device with the hw plugin directly (`snd_pcm_hw_open`, `snd_ctl_hw_open`), so it needs no ALSA configuration files; the rootfs has none. It turns on the capture switches with alsa-lib's simple mixer on that control device. The hw plugin opens the card's control node (`/dev/snd/controlCN`) before the PCM node, so blikvmd needs both. The capture is interleaved S16_LE, 5 ms periods, a 100 ms buffer, and monotonic hardware timestamps, from which each packet gets the capture time of its first sample in the server clock (the same clock as the video's capture times). An overrun restarts the stream and marks a gap. The frames are cut into `audio.frame` packets and encoded once for all viewers with Opus in the restricted low-delay mode (CELT only, 2.5 ms look-ahead), VBR, at the lowest rate any viewer asks for. On the H616 libopus takes 6.0% of one core at 128 kbit/s, 10 ms frames and complexity 10 (4.6% at complexity 5, which measured up to 2.7 dB worse in noise-to-mask ratio on tonal material).

Transports:

- MJPEG and WebCodecs modes use `/api/audio/ws`, a WebSocket of its own, so a switch of the video mode does not cut the sound and audio never waits behind a large video frame. The browser decodes Opus with WebCodecs `AudioDecoder`, or asks for raw PCM where it has none (1.5 Mbit/s, for a LAN). A packet that waited more than 200 ms for the socket is dropped instead of sent late, and the socket's send buffer is small (8 KiB), so a slow link loses sound instead of building up delay.
- WebRTC mode sends an Opus track (payload type 111, stereo) in the same peer connection. The page always offers a receive-only audio transceiver and turns the track on and off over the video socket, so audio needs no new negotiation. The track has its own stream ID, so the browser does not delay the video to keep lip sync. Its RTP timestamps count samples (each packet's is the previous one's plus its samples, so the browser's jitter buffer sees no gap or overlap), starting from the capture time at 48 kHz; since the capture chip's clock drifts against the board's, the video socket's `stats` message carries `audio_clock`, the capture time of a recent timestamp. The video's link estimate leaves room for the audio's rate.

Playback: an AudioWorklet plays the packets on a schedule, each at its capture time plus a target delay. The target is the largest capture-to-arrival delay of the last 10 s (a packet that arrives after its turn is a gap in the sound), plus the decode time, 3 ms and the output latency of the sound card; it is never below the video's capture-to-display latency, so the sound does not lead the picture, and the video is never delayed for the sound. The first 10 packets only measure the delay, so playout starts at the target. When the player runs early or late it plays up to 0.2% slower or faster, and it learns the clock drift between the board and the sound card (up to 1%), from small errors only; more than 60 ms off, or after an underrun, it waits or skips to the schedule. In WebRTC mode the browser's jitter buffer does this, and the page raises its `jitterBufferTarget` when the sound would lead the picture.

The button in the top bar turns audio on (it starts off on every page load; browsers need a click before they play sound), and the slider sets the volume (kept in local storage). The debug overlay shows the transport, the target, the schedule error, the buffer, the drift, underruns, the bit rate and the encode time.

Audio WebSocket protocol: connect to `/api/audio/ws`; the checks are the same as for `/api/ws`. Text messages are JSON with a type `t`.

| From the browser | Meaning |
| --- | --- |
| `{"t":"start","format":"opus","preset":"low"}` | Start packets; `format` is `opus` or `pcm`; `preset` (or `bitrate` in bit/s) is optional |
| `{"t":"bitrate","preset":"low"}` | Change the rate |
| `{"t":"stop"}` | Stop packets |
| `{"t":"ping","id":N}` | Answered with `pong` |

| From the server | Meaning |
| --- | --- |
| `{"t":"hello","formats":["opus","pcm"],"rate":48000,"channels":2,"frame_ms":10,"bitrate":128000,"presets":{...},"header_len":24}` | First message |
| `{"t":"started","format":"opus","rate":48000,"channels":2,"frame_samples":480}` | Packets follow |
| binary | One packet: a 24-byte header, then one Opus packet or interleaved S16_LE PCM |
| `{"t":"stats","audio":{...},"drops":N,"late":N,"send_ms":...}` | Every second while started |
| `{"t":"stopped"}`, `{"t":"error","error":"..."}` | |

Header fields, big endian: version (1, 1 byte), flags (bit 0: packets were lost before this one), samples per channel (2 bytes), sequence number (4 bytes; lost packets count), capture time of the first sample and send time (8 bytes each, Unix microseconds, server clock).

Measured in headless Chrome against the UI demo on loopback (a fake capture that clicks at every whole second; the page times each click at playout from `AudioContext.getOutputTimestamp`): capture to heard 74 to 78 ms on the socket path and 97 to 103 ms with WebRTC, of which 45 ms is the headless sink's output latency. On the socket path the rest is the 10 ms frame and encode (11 ms), the network (1.5 ms), decode (0.3 to 1.4 ms), the jitter margin and the Opus look-ahead (2.5 ms); with WebRTC it is the browser's jitter buffer (35 to 38 ms) and its playout. The headless sinks drift by 0.2 to 1% and change their output latency during a run, so the drift control was checked in a simulation of the worklet instead: with the board clock 100 or 500 ppm off, it learned the drift to 1 ppm, stayed within 1 to 2 ms of the schedule (95th percentile) over 10 minutes, and had no underruns while the target was above the worst delay. Not yet measured on the board.

## Security model

- HTTPS only, TLS 1.2 or later. A plain HTTP listener on port 80 (`server.http-redirect`) answers every request with a 308 redirect to the same path on HTTPS and serves nothing else. If the Host header is missing or not a plain host name or IP address, the redirect goes to the box's own IPv4 address.
- No HSTS header: browsers would then refuse to open the box at all when its certificate is self-signed or replaced by one they do not trust, with no way to click through.
- There is no default password. Until a password is set (on the setup page with the code from the front screen, or with `blikvmd passwd`), only the setup page works.
- The password is the admin account's Linux password. blikvmd never sees the hash: the root helper checks it with `unix_chkpwd`, at most one check at a time, with a global backoff after wrong passwords. Sessions are bound to a SHA-256 of the hash that the helper reports, so a password change ends other sessions within 2 seconds.
- Logins are limited per client IP with a token bucket (golang.org/x/time/rate): `auth.login-attempts` tries, refilled evenly over `auth.login-window`, so with the defaults an IP gets 5 tries and then one more each minute. A successful login resets the IP. A refused try gets 429 with `Retry-After`. The limiter tracks at most 10000 addresses and forgets an address once its bucket is full again; while it is full, new addresses are refused, so a flood from many addresses can also lock out a legitimate new address for a while.
- The setup page (before a password is set) is limited the same way per IP, and wrong codes also count for all clients together: one attempt every few seconds at most, and after a few wrong codes the code is replaced and setup pauses, longer after each round. Someone on the network can therefore delay the first setup; this is by design, because a code that can be guessed without limit would be worse. The front screen always shows the current code.
- Settings that can lock the owner out or give root (password, SSH keys and mode, TLS certificate, updates, factory reset) need the current password again, and a wrong one counts as a failed login.
- Sessions are random 256-bit tokens. They are kept in `<data-dir>/sessions.yaml` (mode 0600) so a restart or update does not log users out (a file that does not decode is logged and blikvmd starts with no sessions); the file holds only SHA-256 hashes of the tokens, never the tokens. The cookie `__Host-blikvmd` is Secure, HttpOnly, SameSite=Strict and Path=/. Sessions expire after `auth.session-idle` without use and after `auth.session-max` in total. Removing a user from the passwd file ends that user's sessions at their next request.
- CSRF: every state-changing request must carry the per-session token in `X-CSRF-Token` (the WebSocket carries it in the URL), and requests with a cross-site `Origin` or `Sec-Fetch-Site` are refused. Login also refuses cross-origin requests.
- Headers: a strict Content-Security-Policy (no inline script or style, no framing), `X-Content-Type-Options`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, `Cache-Control: no-store` on the API.
- Image names are restricted to `[A-Za-z0-9][A-Za-z0-9._+-]*` (up to 200 characters), so uploads cannot leave the image directory. Uploads go to a temporary file and are renamed when complete.
- Every logged in user has full control. There are no roles.
- On the BliKVM image the daemon runs as the `blikvmd` user with only `CAP_NET_BIND_SERVICE`; system changes go through the root helper. Run as root, blikvmd runs the helper in its own process.
- The `blikvmd` group owns every `/dev/gpiochip*`, because the ATX lines are requested through the GPIO character device. A compromised daemon can therefore drive any GPIO line that the kernel has not given to a driver, not only the power and reset buttons. Moving the ATX lines behind the root helper would close this.
- WebRTC media goes only to the peer that signaled over an authenticated WebSocket; the media is encrypted with DTLS-SRTP.

## What v1 does not do

- EDID control (UVC has none).
- Roles or two-factor login.
