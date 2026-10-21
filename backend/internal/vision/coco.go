package vision

// COCONames are the 80 classes of the stock YOLOv8 model, in output order.
var COCONames = []string{"person", "bicycle", "car", "motorcycle", "airplane", "bus", "train", "truck", "boat",
	"traffic light", "fire hydrant", "stop sign", "parking meter", "bench", "bird", "cat", "dog", "horse", "sheep",
	"cow", "elephant", "bear", "zebra", "giraffe", "backpack", "umbrella", "handbag", "tie", "suitcase", "frisbee",
	"skis", "snowboard", "sports ball", "kite", "baseball bat", "baseball glove", "skateboard", "surfboard",
	"tennis racket", "bottle", "wine glass", "cup", "fork", "knife", "spoon", "bowl", "banana", "apple", "sandwich",
	"orange", "broccoli", "carrot", "hot dog", "pizza", "donut", "cake", "chair", "couch", "potted plant", "bed",
	"dining table", "toilet", "tv", "laptop", "mouse", "remote", "keyboard", "cell phone", "microwave", "oven",
	"toaster", "sink", "refrigerator", "book", "clock", "vase", "scissors", "teddy bear", "hair drier", "toothbrush"}

// categoryOf maps detector classes onto the SokoFiti taxonomy. A model fine-tuned on the SokoFiti
// categories should replace this with its own names (class names equal to category names map to
// themselves). Classes missing here fall into "Other".
var categoryOf = map[string]string{
	"bicycle": "Vehicles", "car": "Vehicles", "motorcycle": "Vehicles", "bus": "Vehicles", "truck": "Vehicles",
	"backpack": "Fashion", "handbag": "Fashion", "suitcase": "Fashion", "tie": "Fashion", "umbrella": "Fashion",
	"bottle": "Food", "banana": "Food", "apple": "Food", "sandwich": "Food", "orange": "Food", "broccoli": "Food",
	"carrot": "Food", "hot dog": "Food", "pizza": "Food", "donut": "Food", "cake": "Food",
	"wine glass": "Home", "cup": "Home", "fork": "Home", "knife": "Home", "spoon": "Home", "bowl": "Home",
	"chair": "Home", "couch": "Home", "bed": "Home", "dining table": "Home", "bench": "Home", "potted plant": "Home",
	"vase": "Home", "clock": "Home", "microwave": "Home", "oven": "Home", "toaster": "Home", "sink": "Home",
	"refrigerator": "Home", "toilet": "Home",
	"tv": "Electronics", "laptop": "Electronics", "mouse": "Electronics", "remote": "Electronics",
	"keyboard": "Electronics", "cell phone": "Electronics",
	"horse": "Agriculture", "sheep": "Agriculture", "cow": "Agriculture", "bird": "Agriculture",
}

var categories = map[string]bool{"Electronics": true, "Fashion": true, "Home": true, "Food": true,
	"Agriculture": true, "Services": true, "Vehicles": true, "Other": true}

// CategoryOf returns the SokoFiti category for a detector class ("" for people, who are not products).
func CategoryOf(class string) string {
	if class == "person" {
		return ""
	}
	if c, ok := categoryOf[class]; ok {
		return c
	}
	if categories[class] { // fine-tuned model that emits SokoFiti categories directly
		return class
	}
	return "Other"
}
