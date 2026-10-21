# Capture verification (Week 4)

After the Week 3 gate accepts a photo (`capture.accepted`), the **verifier** service decides what it is and whether it can be trusted, and emits `capture.verified`. Sellers read the outcome from `GET /v1/captures/{id}`.

## Order of work (cheapest and most decisive first)

1. **Screen-recapture forensics.** A heuristic (spectral analysis) always runs; the trained classifier runs if `moire.onnx` is deployed.
2. **Hard reject before spending anything.** If the *trained model* says screen with probability > 0.7, the capture is `rejected`. No detector or LLM call is made.
3. **Object detection** (YOLO, if deployed): what is physically in the frame.
4. **LLM enrichment** with the detections as context: title, description, category, subcategory, condition, confidence.
5. **Consistency**: does what the detector sees match the category the LLM assigned?
6. **Verdict.**

## Verdicts

| Status | When | Seller sees |
|---|---|---|
| `verified` | nothing below fired | "Your photo is verified." (suggested listing details included) |
| `review` | any of the reasons below | a reason-specific message; a human reviews it |
| `rejected` | trained model's screen score > 0.7 | "This looks like a photo of a screen…" |
| `pending_enrichment` | a provider or the model runner is down | "We are checking your photo." Retried every 5 min |
| `enrichment_failed` | down for 1 hour (12 attempts), or every provider refused the request | "…take it again." |

Review reasons (`reasons[]`, stable codes): `possible_screen_recapture` (model score 0.5–0.7, or heuristic ≥ 0.75), `category_mismatch` (detector's top class maps to another category at confidence > 0.8), `no_object_detected` (people never count as products), `object_inconclusive` (matching class ≤ 0.6, or other class ≤ 0.8), `low_confidence` (LLM confidence < 0.6; exactly 0.6 passes), `enrichment_unparseable`. Reasons accumulate. Verdicts are **final**: a duplicate worker or a redelivered event cannot overwrite one.

Sellers are shown messages, never scores or thresholds, which would help someone game the checks.

## Why the heuristic can never reject

The spectral heuristic finds the periodic pixel grid and moiré beats of a photographed display, with no training data. It is also fooled by genuinely periodic things (fine weaves such as kitenge, tiled floors, corrugated roofing). Rejecting a real seller's real fabric is worse than letting a borderline photo wait for a human, so the heuristic routes to **review only**. Only the trained classifier, calibrated on real data, may reject.

**Calibration status: synthetic data only.** On generated scenes the heuristic scored natural images ≤ 0.47, fabric-like patterns ≤ 0.72, simulated screen recaptures 1.0; the review threshold is 0.75. These numbers say the algorithm works as designed; they do **not** say what the false-positive rate is on real Kenyan market photos. Measure that (and re-tune `HeuristicReviewThreshold`) on real captures before relying on it. Two defensive details, one-direction pattern damping and masking of the JPEG block lattice, are kept as precautions; the one-direction rule is proven by a test, the lattice mask is not (no synthetic case needed it).

## Without model weights (allowed until deployed)

| Missing | Effect |
|---|---|
| `moire.onnx` | heuristic only (review-only); no hard reject |
| `yolo.onnx` | no object-consistency check; LLM confidence still routes to review |
| model runner **down** (not merely missing) | `pending_enrichment`, retried: unchecked images are **not** let through |

See `models/README.md` for the model contracts. A COCO-trained detector maps only some classes to SokoFiti categories (`internal/vision/coco.go`); expect many `no_object_detected`/`object_inconclusive` reviews until a detector fine-tuned on local goods replaces it.

## Known gaps

- The category checked is the **LLM's**; the seller's own choice and the human review queue/moderator tool arrive with listings (Week 5) and admin (later). Until then `review` is a status, not a workflow.
- Seller notifications (push/SMS) are not built; the app polls `GET /v1/captures/{id}`.
- The verifier processes one capture at a time per replica; scale by adding replicas up to the topic's partition count.
- Per-provider cost is recorded but there is no spend dashboard yet.
