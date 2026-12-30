# LBSG Proxy – Android APK

Self-contained Minecraft Bedrock proxy APK. No Termux required.

## What it does
- Runs the full Go proxy as a foreground service on the phone
- Native UI with:
  - **Register** / Login (creates the site account)
  - Start / Stop proxy
  - Add Xbox accounts via Microsoft device-code
  - Select / manage accounts
  - Verify ID status

## Build on GitHub
1. Push this repo to GitHub
2. Go to Actions → Build APK → Run workflow
3. Download the APK from the artifacts

## Local build notes
- Go 1.26+ required for the binary
- The workflow cross-compiles `GOOS=android GOARCH=arm64` and packs it into the APK assets
- First launch of the app extracts the binary and starts it when you press Start

## Usage on phone
1. Install the APK
2. Open app → Register a username/password → Login
3. Press **Start Proxy**
4. Add Xbox account (device code flow)
5. In Minecraft add server: your phone’s local IP, port **19132**

The proxy listens only on the phone. Friends on the same Wi-Fi can join using the phone’s IP. For internet play use a tunnel later if needed.
"# proxy-apk" 
