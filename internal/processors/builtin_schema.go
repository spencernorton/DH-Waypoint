package processors

import (
	"encoding/json"

	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
)

// configurationSchema describes a plugin's configuration so that a client can
// offer a form for it. The built-in schemas are descriptions only: they are
// not part of the stored manifest, because a better description must not start
// a new pass over the catalogue. inspectBuiltin remains the check.
func configurationSchema(driver string, m v1.Manifest) json.RawMessage {
	if schema, ok := builtinSchemas[driver]; ok {
		return schema
	}
	if len(m.ConfigurationSchema) > 0 {
		return m.ConfigurationSchema
	}
	return json.RawMessage(`{"type":"object"}`)
}

const patternSchema = `{"type":"string","minLength":1,"maxLength":512}`

var builtinSchemas = map[string]json.RawMessage{
	v1.DriverBuiltinFilter: json.RawMessage(`{
 "type":"object","additionalProperties":false,"properties":{
  "block_patterns":{"type":"array","title":"Block names that match","description":"Regular expressions (Go syntax), tried on the torrent name and its file paths.","items":` + patternSchema + `},
  "allow_patterns":{"type":"array","title":"Always allow names that match","description":"Regular expressions for the torrent name. A match wins over every block rule.","items":` + patternSchema + `},
  "blocked_extensions":{"type":"array","title":"Blocked file extensions","description":"For example exe or scr.","items":{"type":"string","minLength":1}},
  "blocked_release_groups":{"type":"array","title":"Blocked release groups","items":{"type":"string","minLength":1}},
  "min_size_bytes":{"type":"integer","title":"Smallest size in bytes","description":"0 sets no limit.","minimum":0,"default":0},
  "max_size_bytes":{"type":"integer","title":"Largest size in bytes","description":"0 sets no limit.","minimum":0,"default":0},
  "reason":{"type":"string","title":"Reason","description":"Recorded with every torrent this filter blocks. Empty records the rule that matched."},
  "tag_only":{"type":"boolean","title":"Tag instead of blocking","description":"Needs at least one tag.","default":false},
  "tags":{"type":"array","title":"Tags to add","items":{"type":"string","minLength":1}}
 }}`),
	v1.DriverBuiltinRegex: json.RawMessage(`{
 "type":"object","additionalProperties":false,"required":["rules"],"properties":{
  "rules":{"type":"array","title":"Rules","description":"Every matching rule adds its tags and weight. The first matching rule with a content type sets the type.","minItems":1,"maxItems":64,"items":{
   "type":"object","additionalProperties":false,"required":["id","pattern"],"properties":{
    "id":{"type":"string","title":"Name","description":"Unique within this plugin.","minLength":1,"maxLength":64},
    "pattern":{"type":"string","title":"Pattern","description":"Regular expression (Go syntax).","minLength":1,"maxLength":512},
    "target":{"type":"string","title":"Look in","description":"The torrent name, its file paths, or both (any).","enum":["name","files","any"],"default":"name"},
    "content_type":{"type":"string","title":"Content type","enum":["movie","tv_show","music","ebook","audiobook","comic","game","software","xxx"]},
    "add_tags":{"type":"array","title":"Tags to add","items":{"type":"string","minLength":1}},
    "weight":{"type":"number","title":"Weight","description":"Added to the score of the dimension.","default":0},
    "dimension":{"type":"string","title":"Score dimension","default":"score"},
    "video_resolution":{"type":"string","title":"Video resolution"},
    "video_source":{"type":"string","title":"Video source"},
    "video_codec":{"type":"string","title":"Video codec"},
    "release_group":{"type":"string","title":"Release group"}
   }}},
  "exclude_dimension":{"type":"string","title":"Block on score dimension","description":"Together with a limit, blocks torrents whose score reaches it."},
  "exclude_threshold":{"type":"number","title":"Block at score"},
  "exclude_reason":{"type":"string","title":"Reason for blocking"}
 }}`),
	v1.DriverBuiltinLiveness: json.RawMessage(`{
 "type":"object","additionalProperties":false,"properties":{
  "min_seeders":{"type":"integer","title":"Seeders needed to count as live","minimum":0,"default":1},
  "exclude_dead":{"type":"boolean","title":"Block dead torrents","description":"A torrent that no tracker has reported on yet is unknown, never dead.","default":false},
  "exclude_reason":{"type":"string","title":"Reason for blocking","default":"tracker_swarm_dead"},
  "tag_live":{"type":"string","title":"Tag for live torrents"},
  "tag_dead":{"type":"string","title":"Tag for dead torrents"},
  "weight_dimension":{"type":"string","title":"Score dimension","default":"liveness"},
  "live_weight":{"type":"number","title":"Weight when live","default":0},
  "dead_weight":{"type":"number","title":"Weight when dead","default":0}
 }}`),
}
