# Model weights

The model runner loads `moire.onnx` and `yolo.onnx` from this directory (mounted read-only at `/models`).
**Both are optional.** Without them the verifier skips that check and still works: object-consistency is
skipped, and screen-recapture detection falls back to the built-in heuristic (review-only, never rejects).
Weights are not committed (`*.onnx` is git-ignored).

| File | Contract |
|---|---|
| `yolo.onnx` | Input `[1,3,640,640]` float32, RGB, letterboxed with grey 114 padding, pixels scaled to 0..1. Output `[1, 4+nc, anchors]` (YOLOv8 export layout: rows 0-3 = cx,cy,w,h in input pixels; remaining rows = per-class scores). The stock COCO-80 model works out of the box; a model fine-tuned on SokoFiti categories needs `YOLO_CLASSES_FILE` (JSON array of class names). |
| `moire.onnx` | Input `[1,3,224,224]` float32, RGB, ImageNet mean/std normalised. Output one value (screen probability) or two (logits: natural, screen). Spec: MobileNetV3-Small, INT8. |

A typical way to produce the stock detector (check your tooling's current syntax): `yolo export model=yolov8n.pt format=onnx imgsz=640 opset=13`.
Training the screen-recapture classifier needs labelled real data (spec: 5,000+ images per class); none ships with this repo.
