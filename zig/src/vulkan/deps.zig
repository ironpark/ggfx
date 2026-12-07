const build_options = @import("build_options");

const standalone = @hasDecl(build_options, "vulkan_standalone") and build_options.vulkan_standalone;
const base = if (standalone) @import("ggfx") else @import("root");

pub const abi = base.abi;
pub const errors = base.errors;
pub const dynlib = base.dynlib;
pub const sync = base.sync;
pub const handles = base.handles;
pub const state_cache = base.state_cache;
pub const upload_arena = base.upload_arena;
pub const pixel_regions = base.pixel_regions;
pub const vertex_cache = base.vertex_cache;
pub const replayer = base.replayer;
