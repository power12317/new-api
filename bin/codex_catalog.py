"""Generate the offline capability index from OpenAI Codex models.json on stdin."""
import collections
import json
import sys

source = json.load(sys.stdin)["models"]
# Do not vendor prompts, account policy, upgrade notices or client settings.
fields = set("""slug display_name priority input_modalities supported_reasoning_levels
default_reasoning_level shell_type support_verbosity default_verbosity apply_patch_tool_type
web_search_tool_type supports_search_tool supports_image_detail_original supports_reasoning_effort_updates
supports_reasoning_summary_parameter supports_reasoning_summaries supports_parallel_tool_calls
experimental_supported_tools tool_mode multi_agent_version multi_agent_reasoning_effort
additional_speed_tiers service_tiers default_service_tier context_window max_context_window
node_repl_auto_review_required node_repl_disabled truncation_policy prefer_websockets use_responses_lite""".split())
rows = [{k: v for k, v in model.items() if k in fields and v is not None}
        for model in source]
for row in rows:
    for level in row.get("supported_reasoning_levels", []):
        level.pop("description", None)
defaults = {}
for key in sorted(set.intersection(*(set(row) for row in rows))):
    values = collections.Counter(json.dumps(row[key], sort_keys=True) for row in rows)
    value, count = values.most_common(1)[0]
    if count > 1:
        defaults[key] = json.loads(value)
for row in rows:
    for key, value in defaults.items():
        if row[key] == value:
            del row[key]
print('{"defaults":' + json.dumps(defaults, separators=(',', ':')) + ',"models":[')
print(',\n'.join(json.dumps(row, separators=(',', ':')) for row in rows))
print(']}')
