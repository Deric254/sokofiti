# Live-camera capture protocol (Week 3)

Goal (spec 1.1): a listing photo must be taken live, by the real app, on a real device, of something physically in front of the seller. There is no gallery path anywhere.

## Client steps

1. `POST /v1/capture/nonce` → `{nonce, expires_at}`. **The camera opens only after this succeeds.**
2. Open the live camera. Take the photo. Record `taken_at` (device clock, immediately before the shutter) and a GPS fix.
3. **`sensor_hash`** = lowercase hex SHA-256 of the *exact JPEG bytes that will be uploaded*.
4. **Attestation.** Compute `binding = hex(SHA-256(nonce + ":" + sensor_hash))` (the ASCII string, a colon between). Ask the platform to attest with that binding:
   - Android, Play Integrity *classic* request: `nonce = base64url_nopad(SHA-256(nonce + ":" + sensor_hash))` (the raw 32 digest bytes, URL-safe, no padding).
   - Play Integrity *standard* request: `requestHash = binding` (hex).

   Send the returned token as `attestation_token`. A token is valid only for this one nonce and image.
5. `POST /v1/listings/upload` as `multipart/form-data`:

| Field | Value |
|---|---|
| `image` | the JPEG file part |
| `nonce` | from step 1 |
| `attestation_token` | from step 4 (≤ 16 KB) |
| `sensor_hash` | from step 3 |
| `exif_timestamp` | `taken_at` as RFC 3339 **with the device's UTC offset**, e.g. `2026-10-18T12:00:00+03:00` |
| `lat`, `lng` | decimal degrees |
| `accuracy_m` | GPS horizontal accuracy in metres (must be ≤ 100) |

Unknown or duplicate fields are rejected.

## What the server checks, in order

Authenticated seller (shop exists, not suspended) → rate limit → well-formed multipart → **nonce consumed** (exists, unexpired, issued to this user, never used) → image ≤ 8 MB, SHA-256 equals `sensor_hash`, decodes as a JPEG, dimensions sane (at least one side ≥ 640 px, no side > 12 000 px, ≤ 40 MP) → claimed time is ≤ 5 min old, not > 60 s in the future, not before the nonce was issued → **the photo's own EXIF `DateTimeOriginal` agrees with the claimed time (±10 s, compared as wall-clock)** → GPS valid, accuracy ≤ 100 m, and within 500 m of the photo's own EXIF GPS tag if it has one → photo not previously used (SHA-256 unique platform-wide) → **device attestation valid and bound to this nonce + image** → image stored → `capture.accepted` event appended.

The server never trusts a client-supplied number it can derive from the image itself.

## Responses and what the app should do

Every failure after the nonce check **burns the nonce**: request a new one and retake the photo.

| Status | `error.code` | Meaning / app action |
|---|---|---|
| 201 | — | accepted; body `{capture: {id, status, width, height, …}}` |
| 202 | — | accepted, still being recorded; poll later (`capture_id` in body) |
| 400 | `bad_request` | malformed request (app bug) |
| 401 | `unauthorized` | refresh token / log in |
| 403 | `forbidden` | no shop, or shop suspended |
| 403 | `invalid_nonce` | expired, used, or not yours: get a new nonce |
| 403 | `attestation_failed` | device/app not trusted: tell the user; do not retry blindly |
| 409 | `duplicate_image` | this photo was already used: take a new one |
| 413 / 415 | `too_large` / `unsupported_media_type` | app bug |
| 422 | `stale_photo`, `future_photo`, `predates_nonce` | clock / timing: retake now; check device clock |
| 422 | `exif_missing`, `exif_mismatch`, `not_jpeg`, `hash_mismatch`, `image_size`, `image_dimensions` | image not an untouched camera photo: retake |
| 422 | `bad_gps`, `gps_inaccurate`, `gps_mismatch` | move to open sky / a window and retake |
| 429 | `rate_limited` | honour `Retry-After` |
| 503 | `unavailable` | transient (incl. attestation provider outage): retry with a **new** nonce |

## Configuration

| Variable | Notes |
|---|---|
| `S3_ENDPOINT`, `S3_BUCKET`, `S3_ACCESS_KEY`, `S3_SECRET_KEY`, `S3_REGION` | Production: Cloudflare R2 (`S3_REGION=auto`); create the bucket first. |
| `BLOB_DIR` | Development and CI instead of the S3 variables (the compose stack sets `/blobs`). Set one of the two, never both; production refuses `BLOB_DIR`. |
| `ATTESTATION_PROVIDER` | `dev` (default, **no real checking**, refused in production) or `play_integrity` |
| `PLAY_PACKAGE_NAME`, `PLAY_SERVICE_ACCOUNT_FILE` | Google service-account JSON with Play Integrity access |
| `PLAY_CERT_SHA256` | base64url SHA-256 of the app signing certificate; **required in production** |

Production requires full device integrity (`MEETS_DEVICE_INTEGRITY`) and a Play-recognised app build; rooted devices and emulators are rejected.

## Android integration (for the app that embeds `sokofiti_capture`)

Manifest: `CAMERA`, `ACCESS_FINE_LOCATION`. `android/app/build.gradle`: `minSdk 21` or higher and
`implementation "com.google.android.play:integrity:1.4.0"`. The app must be linked to a Google Cloud project in Play Console with the Play Integrity API enabled.

In `MainActivity` (Kotlin), register the channel that `PlayIntegrityProvider` calls:

```kotlin
override fun configureFlutterEngine(flutterEngine: FlutterEngine) {
    super.configureFlutterEngine(flutterEngine)
    MethodChannel(flutterEngine.dartExecutor.binaryMessenger, "com.sokofiti/play_integrity")
        .setMethodCallHandler { call, result ->
            if (call.method != "requestToken") return@setMethodCallHandler result.notImplemented()
            val nonce = call.argument<String>("nonce") ?: return@setMethodCallHandler result.error("args", "nonce missing", null)
            IntegrityManagerFactory.create(applicationContext)
                .requestIntegrityToken(IntegrityTokenRequest.builder().setNonce(nonce).build())
                .addOnSuccessListener { result.success(it.token()) }
                .addOnFailureListener { result.error("integrity", it.message, null) }
        }
}
```

Usage in the app:

```dart
final flow = CaptureFlow(
  client: CaptureClient(baseUrl: apiUrl, accessToken: auth.freshAccessToken),
  takePhoto: () async => (await Navigator.of(context).push<CapturedPhoto>(
        MaterialPageRoute(builder: (_) => const CameraCaptureScreen()))) ??
      (throw const CaptureException(code: 'cancelled', message: 'Photo cancelled.')),
  locate: currentLocationFix,
  attestation: kReleaseMode ? PlayIntegrityProvider() : DevAttestationProvider(),
);
final capture = await flow.run(); // catch CaptureException; if e.needsNewNonce, offer "Retake"
```

## Known limits (by design, for now)

- Android only; iOS (App Attest) arrives with the iOS app.
- The original photo, including its GPS tag, is stored privately as the proof artifact. A stripped public rendition is produced when listings are published (Week 5).
- Moiré/screen-recapture and object-consistency checks run on stored captures in Week 4.
- A determined attacker with a genuinely attested device pointing its camera at a screen is the Week 4 problem; this week makes sure that photo is live, fresh, unique, on-location and from a real device.
