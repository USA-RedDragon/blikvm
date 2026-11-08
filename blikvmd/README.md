# blikvmd

blikvmd is a KVM-over-IP daemon for the BliKVM v4 (MangoPi MCore, Allwinner H616). It replaces the vendor application. It is one static Go binary with no runtime dependencies.

## What it does

- Video: captures MJPEG from the HDMI capture chip (MacroSilicon MS2131, UVC) with native V4L2 mmap capture and sends the frames to browsers without re-encoding, as a multipart MJPEG stream and as single snapshots. The capture runs only while at least one viewer or snapshot request is active, and stops `video.idle_stop` after the last viewer leaves. Identical consecutive frames can be dropped to save bandwidth.
- Keyboard and mouse: creates a USB gadget through configfs with a boot keyboard, an absolute mouse, an optional relative mouse, and a mass storage function. The browser sends input over a WebSocket. Keys are mapped from `KeyboardEvent.code` to HID usages, so the result does not depend on the browser's keyboard layout. The host's Num, Caps and Scroll Lock LEDs are shown in the UI. Text can be typed into the host as keystrokes (ASCII, US layout).
- Virtual media: stores images in a data directory. Upload, list, delete, and attach an image as a read-only CD-ROM or as a disk (read-only or read-write). Eject.
- ATX: short press and long press of the power button, reset, and the power and disk LED state. The UI asks for confirmation before each press, and the API refuses requests without `"confirm": true`.
- Front screen: shows host name, IP address, CPU temperature, uptime, load, memory, number of stream viewers, USB state, and the host power LED on the 240x240 panel. While no password is set it shows the setup view instead: the URL to open and the setup code, with a bar that shrinks until the code changes.
- Front buttons. The upper button (KEY_DISPLAYTOGGLE) turns the screen on and off; in the setup view the screen comes back on after 30 seconds or when the code changes. A short press of the lower button (KEY_INFO) shows the IPv4 address and a QR code of the web UI URL for 10 seconds. Holding the lower button for 0.5 seconds shows "Hold to reboot" with a bar that fills over 5 seconds; releasing early cancels. When the bar is full, "Rebooting in 5" counts down, and either button cancels. Then blikvmd writes `reboot` to the FIFO `screen.reboot_request` (default `/run/blikvm/reboot`), which the root helper `blikvm-reboot` reads before it runs `/sbin/reboot`; this lets blikvmd run without root. If that FIFO does not exist, blikvmd runs `screen.reboot_command` instead (default `/sbin/reboot`, which stops the services cleanly). `screen.reboot = "dry-run"` shows the views without rebooting, and `"disabled"` turns the gesture off. The screen turns on for these views even if it was switched off.

The fan, buzzer and activity LED are handled by kernel drivers. blikvmd does not touch them.

## Build

The top level `build.sh` builds blikvmd with the rest of the stack and copies `out/blikvmd` and `out/blikvmd.example.toml`. To build only blikvmd:

```sh
docker build -t blikvmd blikvmd
docker run --rm -v "$PWD/out:/out" blikvmd
```

Or with a local Go toolchain:

```sh
cd blikvmd
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o blikvmd .
go test ./...
```

The tests run on any Linux PC. Hardware is behind interfaces with fakes in the tests.

## Run

```sh
blikvmd passwd                 # set the password of user "admin"
blikvmd passwd -user ops       # add or change another user
blikvmd serve                  # run the daemon (the default command)
blikvmd probe                  # list capture devices and their MJPEG modes
blikvmd atx-release            # drive the ATX button lines low and exit
blikvmd gadget-up -owner blikvmd   # as root: create and bind the USB gadget for a non-root daemon
blikvmd gadget-down            # as root: remove the USB gadget
blikvmd version
```

All commands take `-config <path>` (default `/etc/blikvmd/config.toml`). `serve` also takes `-debug`. Logs go to stderr.

### First-run setup

While no password is set, the web UI shows a setup page instead of the login page, and every other API call returns 503. blikvmd creates a 5-character setup code in memory at start, shows it on the front screen and logs it at WARN level. The code is never sent over HTTP and never written to disk. It is replaced every 3 minutes (the previous code still works for 30 seconds) and after 5 wrong codes. Enter it on the setup page with a user name and a password of at least 8 characters; blikvmd writes the passwd file the same way as `blikvmd passwd`, and the setup endpoint returns 404 from then on.

The code uses 23 symbols without look-alikes (no 0/O, 1/I/L, 2/Z, 5/S, 8/B, U/V), and case, spaces and dashes do not matter. 23^5 is 6,436,343 codes. Wrong codes are limited for all clients together, because an attacker on the LAN can change IP addresses: at most one attempt every 2 seconds, and after 5 wrong codes the code is replaced and attempts pause for 1 minute, doubling up to 30 minutes. So each code gets at most 5 guesses, a chance of about 1 in 1.3 million, and an attacker gets at most about 240 guesses a day. Per client IP the login limits apply as well. Set the password soon after the first boot.

`passwd` reads the password twice from a terminal, or one line from stdin when stdin is not a terminal. The password must have at least 8 characters.

If blikvmd is killed (SIGKILL, out of memory, a crash) during a button press, the kernel keeps the GPIO line at its last level, so the host would see the button held. blikvmd drives both lines low when it starts, and `blikvmd atx-release` does the same without starting the daemon. Run it from the service manager after the daemon stops, for example `stop_post() { blikvmd atx-release; }` in an OpenRC service, and give the daemon a low OOM score. In the same way, if blikvmd dies after it took over another gadget, it does not rebind that gadget; the next start removes the stale blikvmd gadget.

blikvmd must run as root: it writes configfs, the GPIO character device, the framebuffer, and the backlight, and it listens on port 443.

## Configuration

One TOML file, by default `/etc/blikvmd/config.toml`. Every key is optional. If the file does not exist at the default path, blikvmd uses the defaults. Unknown keys are an error. `config.example.toml` lists every key with its default and an explanation.

Important keys:

| Key | Default | Meaning |
| --- | --- | --- |
| `data_dir` | `/var/lib/blikvmd` | State directory |
| `server.listen` | `:443` | HTTPS listen address |
| `server.http_redirect` | `:80` | Plain HTTP address that only redirects to HTTPS; empty turns it off |
| `tls.cert`, `tls.key` | empty | PEM certificate and key. Empty means self-signed |
| `video.width`, `video.height` | 1920, 1080 | Capture size |
| `video.capture_fps` | 0 | Rate asked of the device; 0 is the highest it offers at the size (50 at 1080p). A frame takes about one capture period to cross USB, so a faster capture means fresher frames |
| `video.fps` | 30 | Most frames a second sent to a viewer; the newest frame is sent at each slot. 0 sends as many as the viewer's connection carries |
| `video.drop_same_frames` | 30 | Drop up to N identical frames in a row; 0 sends all |
| `hid.relative_mouse` | false | Add a relative mouse (uses the fourth IN endpoint) |
| `hid.takeover` | true | Unbind another gadget from the UDC at start and rebind it at exit |
| `atx.mode` | `enabled` | `enabled`, `dry-run` or `disabled` |
| `screen.rotation` | 270 | Clockwise rotation of the panel image |

### State directory

```
/var/lib/blikvmd/
  passwd          user:argon2id-hash lines, mode 0600
  sessions.json   login sessions (token hashes only), mode 0600
  tls/cert.pem    self-signed certificate, created on first start
  tls/key.pem     its private key, mode 0600
  msd/            disk images (msd.dir)
```

To use your own certificate, set `tls.cert` and `tls.key`. To get a new self-signed certificate, delete `tls/` and restart. The SHA-256 fingerprint of the certificate is logged at start so you can check it in the browser.

## Running without root

Run as root, `serve` creates the USB gadget at start and removes it at exit. Run as any other user, it attaches to a gadget that `blikvmd gadget-up -owner <user>` created as root, and leaves it in place at exit. `gadget-up` binds the gadget and gives the user the `/dev/hidg*` nodes and the mass storage `file`, `cdrom`, `ro` and `forced_eject` attributes. The other devices (`/dev/video*`, `/dev/fb0`, the gpio-keys input device, `/dev/gpiochip*` and the backlight attributes) and the state directory must also be accessible to that user; the BliKVM root filesystem does this in its `blikvmd-prepare` service. The only capability `serve` needs is `CAP_NET_BIND_SERVICE` for ports 80 and 443. When root runs `passwd`, the passwd file gets the owner of the state directory.

## USB gadget

The musb controller has 4 IN endpoints. blikvmd uses:

| Function | IN | OUT | Notes |
| --- | --- | --- | --- |
| `hid.keyboard` | 1 | 0 | Boot keyboard, 8 byte report. LED output reports come through SET_REPORT on EP0 (`no_out_endpoint`) |
| `hid.mouse` | 1 | 0 | Absolute, 8 buttons, X/Y 0..32767, wheel, horizontal pan, 7 byte report |
| `hid.mouse_rel` | 1 | 0 | Optional. Relative, 8 buttons, int8 X/Y, wheel, pan, 5 byte report |
| `mass_storage.disk` | 1 | 1 | One removable LUN |

The serial number is derived from the SoC ID (`/sys/bus/nvmem/devices/sunxi-sid0/nvmem`), so it is stable per board. The gadget is created at start and removed at stop. If another gadget (for example the vendor's `g1`) holds the controller and `hid.takeover` is true, blikvmd unbinds it, and binds it again when blikvmd stops.

## HTTP endpoints

All endpoints are HTTPS. Everything under `/api/` except `/api/login` needs a session cookie. Requests that change state also need the `X-CSRF-Token` header with the token from the login or session response.

| Method and path | Purpose |
| --- | --- |
| `GET /` | Web UI (static, embedded) |
| `POST /api/login` | `{"user","password"}`. Sets the session cookie, returns `{"user","csrf"}` |
| `POST /api/logout` | Ends the session |
| `GET /api/session` | Returns `{"user","csrf","version"}` |
| `GET /api/status` | Device, video, USB, LED, media and ATX state |
| `GET /api/stream.mjpeg` | `multipart/x-mixed-replace` MJPEG stream |
| `GET /api/snapshot.jpg` | One JPEG frame |
| `GET /api/ws?csrf=<token>` | WebSocket for keyboard and mouse input. Sends status every second and LED changes at once |
| `POST /api/hid/paste` | `{"text"}`. Types the text in the background |
| `POST /api/hid/paste/cancel` | Stops a running paste |
| `POST /api/hid/release` | Releases all keys and buttons |
| `POST /api/atx/{power,power-long,reset}` | `{"confirm":true}` presses the button |
| `GET /api/msd` | Images, attached image, free space |
| `PUT /api/msd/images/{name}` | Upload; the body is the image |
| `DELETE /api/msd/images/{name}` | Delete an image that is not attached |
| `POST /api/msd/attach` | `{"name","mode","read_only"}`, mode is `cdrom` or `disk` |
| `POST /api/msd/eject` | Eject |

WebSocket messages from the browser are JSON objects with a type `t`: `k` (key, `c` = `KeyboardEvent.code`, `d` = down), `m` (absolute move, `x`, `y` in 0..32767), `b` (absolute buttons bitmask), `w` (wheel, `dy` positive is up, `dx`), `r` (relative move `dx`, `dy` with buttons `b`), `release`. When the WebSocket closes, all keys and buttons are released.

## Security model

- HTTPS only, TLS 1.2 or later. A plain HTTP listener on port 80 (`server.http_redirect`) answers every request with a 308 redirect to the same path on HTTPS and serves nothing else. If the Host header is missing or not a plain host name or IP address, the redirect goes to the box's own IPv4 address.
- No HSTS header: browsers would then refuse to open the box at all when its certificate is self-signed or replaced by one they do not trust, with no way to click through.
- There is no default password. Until a password is set (on the setup page with the code from the front screen, or with `blikvmd passwd`), only the setup page works.
- Passwords are stored as argon2id hashes (64 MiB, 3 passes, 4 lanes, RFC 9106). Only one hash runs at a time, so login attempts cannot exhaust the 1 GiB of RAM. Unknown users take the same time as known users.
- Failed logins are limited per client IP: after `auth.login_attempts` failures within `auth.login_window`, the IP is locked out for `auth.login_lockout`, doubling for each lockout in a row, up to 30 minutes.
- Sessions are random 256-bit tokens. They are kept in `<data_dir>/sessions.json` (mode 0600) so a restart or update does not log users out; the file holds only SHA-256 hashes of the tokens, never the tokens. The cookie `__Host-blikvmd` is Secure, HttpOnly, SameSite=Strict and Path=/. Sessions expire after `auth.session_idle` without use and after `auth.session_max` in total. Removing a user from the passwd file ends that user's sessions at their next request.
- CSRF: every state-changing request must carry the per-session token in `X-CSRF-Token` (the WebSocket carries it in the URL), and requests with a cross-site `Origin` or `Sec-Fetch-Site` are refused. Login also refuses cross-origin requests.
- Headers: a strict Content-Security-Policy (no inline script or style, no framing), `X-Content-Type-Options`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, `Cache-Control: no-store` on the API.
- Image names are restricted to `[A-Za-z0-9][A-Za-z0-9._+-]*` (up to 200 characters), so uploads cannot leave the image directory. Uploads go to a temporary file and are renamed when complete.
- Every logged in user has full control. There are no roles.
- The daemon runs as root because of configfs, GPIO, the framebuffer and port 443.

## What v1 does not do

- H.264 or WebRTC video. Video is MJPEG only, which needs more bandwidth.
- Audio (the MS2131 has a UAC audio interface; it is not used).
- EDID control (UVC has none).
- Keyboard layouts other than US for paste. Live typing does not depend on the layout.
- Waking the host from USB suspend (remote wakeup).
- Roles or two-factor login.
- Wi-Fi or network configuration.
