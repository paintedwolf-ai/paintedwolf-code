"""Pinned student exports and their signed bundle identities."""

from typing import NamedTuple


class StudentTier(NamedTuple):
    model: str
    text_config: dict[str, int | bool]


STUDENTS = {
    "e4b": StudentTier("gemma4-e4b-paintedwolf", {
        "num_hidden_layers": 42, "hidden_size": 2560, "hidden_size_per_layer_input": 256,
        "num_kv_shared_layers": 18, "enable_moe_block": False,
    }),
    "12b": StudentTier("gemma4-12b-paintedwolf", {
        "num_hidden_layers": 48, "hidden_size": 3840, "hidden_size_per_layer_input": 0,
        "num_kv_shared_layers": 0, "enable_moe_block": False,
    }),
    "26b-a4b": StudentTier("gemma4-26b-paintedwolf", {
        "num_hidden_layers": 30, "hidden_size": 2816, "hidden_size_per_layer_input": 0,
        "num_kv_shared_layers": 0, "enable_moe_block": True, "num_experts": 128,
    }),
}
