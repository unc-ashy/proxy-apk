package main

import (
	"log"
	"os"
	"path/filepath"

	"github.com/sandertv/gophertunnel/minecraft/resource"
)

// HUD resource pack (the look is taken from Boost Proxy). The proxy writes it
// to ./HUDPack on first start (so you can edit it) and serves it to your game
// together with the server's packs. It hides the normal action bar, draws the
// action bar and shows the arraylist in the top-right corner. Modules/hud.go
// sends it as the action bar: first the "Ace Proxy" title (aqua gradient), then
// one row per module that is on.
//
// Tune it: open HUDPack/ui/hud_screen.json - "offset": [ -20, 25 ] is the
// arraylist (x from the right edge, y from the top). Your edits are kept until the pack's version changes
// (then the files are rewritten); delete the HUDPack folder to reset it.
const hudPackDir = "HUDPack"

var hudPackFiles = map[string]string{
	"manifest.json": `{
  "format_version": 2,
  "header": {
    "name": "ACE HUD",
    "description": "ACE HUD: arraylist, top right",
    "uuid": "ea613c61-2b0f-4dae-9cb7-77a6a9c0d471",
    "version": [1, 0, 5],
    "min_engine_version": [1, 20, 0]
  },
  "modules": [
    {
      "type": "resources",
      "description": "ACE HUD ui",
      "uuid": "5a9fdce8-09c5-481c-831d-b35f63c00040",
      "version": [1, 0, 5]
    }
  ]
}
`,
	"ui/hud_screen.json": `{
  "namespace": "hud",

  "ace_arraylist": {
    "type": "label",
    "text": "#hud_actionbar_text_string",
    "anchor_from": "top_right",
    "anchor_to": "top_right",
    "offset": [ -20, 25 ],
    "color": [ 1, 1, 1, 1 ],
    "shadow": true,
    "layer": 101,
    "bindings": [
      { "binding_name": "#hud_actionbar_text_string" }
    ]
  },

  "hud_actionbar_text": {
    "type": "label",
    "anchor_from": "top_right",
    "anchor_to": "top_right",
    "offset": [ -20, 37 ],
    "color": [ 1, 1, 1, 1 ],
    "shadow": true,
    "alpha": 0,
    "layer": 100
  },

  "hud_actionbar_text_area": {
    "type": "panel",
    "anchor_from": "top_right",
    "anchor_to": "top_right",
    "size": [ "100%", "100%" ],
    "layer": 99
  },

  "anim_item_name_text_alpha": {
    "anim_type": "alpha",
    "easing": "linear",
    "duration": 0,
    "from": 0,
    "to": 0
  },

  "root_panel": {
    "modifications": [
      {
        "array_name": "controls",
        "operation": "insert_front",
        "value": [
          { "ace_arraylist@hud.ace_arraylist": {} }
        ]
      }
    ]
  }
}
`,
}

// loadHUDPack returns the HUD pack, or nil if it could not be built.
func loadHUDPack() *resource.Pack {
	// A new pack version: rewrite every file (the old layout would stay otherwise).
	force := false
	if old, err := os.ReadFile(filepath.Join(hudPackDir, "manifest.json")); err == nil {
		force = string(old) != hudPackFiles["manifest.json"]
	}
	for name, content := range hudPackFiles {
		path := filepath.Join(hudPackDir, filepath.FromSlash(name))
		if _, err := os.Stat(path); err == nil && !force {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			log.Println("HUD pack: ", err)
			return nil
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			log.Println("HUD pack: ", err)
			return nil
		}
	}
	pack, err := resource.ReadPath(hudPackDir)
	if err != nil {
		log.Println("HUD pack: could not load:", err)
		return nil
	}
	log.Println("HUD pack loaded")
	return pack
}
