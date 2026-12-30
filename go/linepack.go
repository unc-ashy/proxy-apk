package main

import (
	"encoding/base64"
	"log"
	"os"
	"path/filepath"

	"github.com/sandertv/gophertunnel/minecraft/resource"
)

// Line resource pack. Written to ./LinePack on first start (so you can edit
// it) and served to your game next to the HUD pack. It defines the particle
// "ace:tracer_line" - a small AQUA dot, full bright - that /.tracers chains
// together into a line. Change the colour in particles/tracer_line.json
// ("color": [r, g, b, a], 0-1) and the dot size in "size". Delete the
// LinePack folder to reset it.
const linePackDir = "LinePack"

// white 16x16 texture, tinted aqua by the particle file
const linePackPNG = "iVBORw0KGgoAAAANSUhEUgAAABAAAAAQCAYAAAAf8/9hAAAAFklEQVR42mP4TyFgGDVg1IBRA4aLAQBdePwurSGpXgAAAABJRU5ErkJggg=="

var linePackFiles = map[string]string{
	"manifest.json": `{
  "format_version": 2,
  "header": {
    "name": "ACE Line",
    "description": "Aqua line particle used by /.tracers",
    "uuid": "7eea67e1-0e6a-49cc-87cb-49a8af4fed98",
    "version": [1, 0, 0],
    "min_engine_version": [1, 20, 0]
  },
  "modules": [
    {
      "type": "resources",
      "description": "ACE Line particles",
      "uuid": "19ba8695-3b36-4dbe-b266-3d3e54adbbc1",
      "version": [1, 0, 0]
    }
  ]
}
`,
	"particles/tracer_line.json": `{
  "format_version": "1.10.0",
  "particle_effect": {
    "description": {
      "identifier": "ace:tracer_line",
      "basic_render_parameters": {
        "material": "particles_alpha",
        "texture": "textures/ace/line"
      }
    },
    "components": {
      "minecraft:emitter_rate_instant": { "num_particles": 1 },
      "minecraft:emitter_lifetime_once": { "active_time": 1 },
      "minecraft:emitter_shape_point": {},
      "minecraft:particle_lifetime_expression": { "max_lifetime": 0.35 },
      "minecraft:particle_initial_speed": 0,
      "minecraft:particle_motion_dynamic": {},
      "minecraft:particle_appearance_billboard": {
        "size": [ 0.05, 0.05 ],
        "facing_camera_mode": "lookat_xyz",
        "uv": {
          "texture_width": 16,
          "texture_height": 16,
          "uv": [ 0, 0 ],
          "uv_size": [ 16, 16 ]
        }
      },
      "minecraft:particle_appearance_tinting": {
        "color": [ 0.333, 1.0, 1.0, 1.0 ]
      }
    }
  }
}
`,
}

// loadLinePack returns the line pack, or nil if it could not be built.
func loadLinePack() *resource.Pack {
	png, err := base64.StdEncoding.DecodeString(linePackPNG)
	if err != nil {
		log.Println("Line pack: ", err)
		return nil
	}
	files := map[string][]byte{"textures/ace/line.png": png}
	for name, content := range linePackFiles {
		files[name] = []byte(content)
	}
	for name, content := range files {
		path := filepath.Join(linePackDir, filepath.FromSlash(name))
		if _, err := os.Stat(path); err == nil {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			log.Println("Line pack: ", err)
			return nil
		}
		if err := os.WriteFile(path, content, 0o644); err != nil {
			log.Println("Line pack: ", err)
			return nil
		}
	}
	pack, err := resource.ReadPath(linePackDir)
	if err != nil {
		log.Println("Line pack: could not load:", err)
		return nil
	}
	log.Println("Line pack loaded (aqua tracer line)")
	return pack
}
