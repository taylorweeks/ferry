// Package screens knows this PC's screens, and can add one that only exists
// for the TV. Windows only takes new screens from a display driver. This one is
// Amyuni's, signed by Microsoft, and it's used as it is: see driver/License.txt.
package screens

// Screen is one of this PC's screens, in the pixels of the whole desktop.
type Screen struct {
	ID    string `json:"id"` // Windows' name for it
	X     int32  `json:"x"`
	Y     int32  `json:"y"`
	W     uint32 `json:"w"`
	H     uint32 `json:"h"`
	Main  bool   `json:"main"`
	Extra bool   `json:"extra"` // it only exists for the TV
}
