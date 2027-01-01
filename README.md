# Ferry

Move photos, files, text and links between a Windows PC and an iPhone or iPad, and show the PC's screen on an Apple TV. No account, no cable, and nothing to install on the phone or TV.

## Download

1. **[Download Ferry.exe](../../releases/latest/download/Ferry.exe)** (12 MB) and open it.
2. Windows may say "Windows protected your PC", because the app isn't signed. Click **More info**, then **Run anyway**. Ferry then puts itself with your other programs, adds shortcuts to the Start menu and the desktop, and clears away the download.
3. If Windows asks about network access, allow **private networks** only.
4. Scan the code with your iPhone camera. Both devices need to be on the same Wi-Fi.

It keeps itself up to date: a new version is fetched while it's open, and put in place when you close it or aren't using it.

![Ferry on a PC](docs/screenshot.png)

## What it does

- Sends photos and files both ways, with thumbnails
- Sends text and links, and shares copy and paste
- Turns HEIC photos into JPGs, keeping the date and place
- Walks you through setting up the iPhone Share menu and automatic photo saving
- Shows your screen, with sound, on an Apple TV or a TV with AirPlay
- Shows the screen of an iPhone or iPad on the PC, with sound

## Privacy

Files go straight between your devices on your own Wi-Fi. Ferry uses the internet only to look for new versions of itself on GitHub. They aren't encrypted on the way, so use Ferry at home and not on public Wi-Fi. Anyone who has your code can send files, collect waiting files, open web links on the PC, and use its clipboard.

## Remove it

Open **Settings > Apps** in Windows, find Ferry, and uninstall it. Files that came from your phone stay.

## Show your screen on a TV

![Connecting to a TV](docs/tv.png)

Open **AirPlay**, pick your TV, and type the code it shows the first time. The picture is 1080p at 60 pictures a second, or 30 on an Apple TV from before 2015. With several screens, pick the one to show on the map there, also while it's on the TV. Under **Multiple displays**, choose **Extend desktop to the TV** to give the TV a screen of its own; the first time, Windows asks for permission to add a display driver for that. If it looks wrong, turn off "Use the graphics card" on the same page. Netflix, Apple TV+ and similar apps block copying, so they show up black. Apple TV 3rd generation gets the picture without sound.

If something goes wrong, `%APPDATA%\Ferry\airplay.log` says what happened.

## Show your iPhone on the PC

On your iPhone, open Control Center, tap **Screen Mirroring**, and choose the name of your PC. Its screen appears in a window. To stop, close the window or tap **Stop Mirroring** on the phone. You can turn this off under **AirPlay**; while it's on, anyone on your Wi-Fi can show their screen on the PC.

If something goes wrong, `%APPDATA%\Ferry\ferry.log` says what happened.

## Development

You need Go 1.26 or newer and a MinGW-w64 C compiler. Run `./build.sh`. Run the tests with `go test ./...` on Mac or Linux. A copy you build yourself doesn't install or update itself.

Each push to `main` is built, tested and published by `.github/workflows/build.yml`.

## Credits

Screen mirroring is built on [doubletake](https://github.com/omarroth/doubletake) (LGPL-3.0-or-later). Its source and Ferry's changes to it are in `airplay`. Its decoder for the iPhone's sound follows [FFmpeg](https://ffmpeg.org) (LGPL-2.1-or-later), and [UxPlay](https://github.com/FDH2/UxPlay) documents how iPhones talk to a TV. The extra screen for the TV comes from Amyuni's [USB Mobile Monitor Virtual Display](https://www.amyuni.com) driver. Ferry also includes [qrcode-generator](https://github.com/kazuhikoarase/qrcode-generator) (MIT), [libheif-js](https://github.com/catdad-experiments/libheif-js) (LGPL-3.0) and the Go libraries in `go.mod`. Licenses are in `licenses`. Ferry isn't affiliated with Apple.
