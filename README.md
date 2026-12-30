# Ferry

Move photos, files, text and links between a Windows PC and an iPhone or iPad. No account, no cable, and nothing to install on the phone.

## Download

1. **[Download Ferry.exe](https://github.com/taylorweeks/ferry/raw/main/Ferry.exe)** (10 MB). If the link says "not found", sign in to GitHub first.
2. Move it somewhere permanent, like Documents, then open it.
3. Windows may say "Windows protected your PC", because the app isn't signed. Click **More info**, then **Run anyway**.
4. If Windows asks about network access, allow **private networks** only.
5. Scan the code with your iPhone camera. Both devices need to be on the same Wi-Fi.

![Ferry on a PC](docs/screenshot.png)

## What it does

- Sends photos and files both ways, with thumbnails
- Sends text and links, and shares copy and paste
- Turns HEIC photos into JPGs, keeping the date and place
- Walks you through setting up the iPhone Share menu and automatic photo saving
- Guides you to other free apps for AirPlay, real AirDrop, iMessage and using an iPad as a second screen

## Privacy

Files go straight between your devices on your own Wi-Fi. They aren't encrypted on the way, so use Ferry at home and not on public Wi-Fi. Anyone who has your code can send files, collect waiting files, open web links on the PC, and use its clipboard.

## Remove it

Turn off the switches under "On this PC" in Settings, quit Ferry from its icon by the clock, then delete `Ferry.exe` and `%APPDATA%\Ferry`.

## Build it yourself

Install Go 1.24 or newer and run `./build.sh`. Run the tests with `go test .` on Mac or Linux.

Ferry includes [qrcode-generator](https://github.com/kazuhikoarase/qrcode-generator) (MIT) and [libheif-js](https://github.com/catdad-experiments/libheif-js) (LGPL-3.0). Their licenses are in `licenses`. Ferry isn't affiliated with Apple.
