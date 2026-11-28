"""Builds tiny synthetic ONNX models that exercise the runner and the Go decoding end to end.
They are NOT useful models: 'moire' returns sigmoid(mean(input)); 'yolo' ignores its input and
returns a planted detection (a 'tv', COCO class 62, at anchor 0)."""
import os
import sys

import numpy as np
import onnx
from onnx import TensorProto, helper, numpy_helper

ANCHORS, NC = 50, 80


def moire_model():
    x = helper.make_tensor_value_info("x", TensorProto.FLOAT, [1, 3, 224, 224])
    y = helper.make_tensor_value_info("y", TensorProto.FLOAT, [1, 1])
    shape = numpy_helper.from_array(np.array([1, 1], dtype=np.int64), "shape")
    nodes = [
        helper.make_node("ReduceMean", ["x"], ["m"], keepdims=0),
        helper.make_node("Reshape", ["m", "shape"], ["r"]),
        helper.make_node("Sigmoid", ["r"], ["y"]),
    ]
    g = helper.make_graph(nodes, "moire", [x], [y], initializer=[shape])
    return helper.make_model(g, opset_imports=[helper.make_opsetid("", 13)], ir_version=8)


def yolo_planted():
    out = np.zeros((1, 4 + NC, ANCHORS), dtype=np.float32)
    out[0, 0, 0], out[0, 1, 0], out[0, 2, 0], out[0, 3, 0] = 320, 320, 320, 160  # cx, cy, w, h
    out[0, 4 + 62, 0] = 0.91  # class 62 = tv
    return out


def yolo_model():
    x = helper.make_tensor_value_info("images", TensorProto.FLOAT, [1, 3, 640, 640])
    y = helper.make_tensor_value_info("output0", TensorProto.FLOAT, [1, 4 + NC, ANCHORS])
    const = helper.make_node("Constant", [], ["c"], value=numpy_helper.from_array(yolo_planted()))
    g = helper.make_graph([const, helper.make_node("Identity", ["c"], ["output0"])], "yolo", [x], [y])
    return helper.make_model(g, opset_imports=[helper.make_opsetid("", 13)], ir_version=8)


def write(models_dir, which=("moire", "yolo")):
    os.makedirs(models_dir, exist_ok=True)
    builders = {"moire": moire_model, "yolo": yolo_model}
    for name in which:
        m = builders[name]()
        onnx.checker.check_model(m)
        onnx.save(m, os.path.join(models_dir, name + ".onnx"))


if __name__ == "__main__":
    write(sys.argv[1], tuple(sys.argv[2:]) or ("moire", "yolo"))
