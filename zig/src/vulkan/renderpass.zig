const std = @import("std");
const deps = @import("deps.zig");
const errors = deps.errors;
const vk = @import("vk.zig");
const loader_mod = @import("loader.zig");
const device_mod = @import("device.zig");
const Allocator = std.mem.Allocator;
const Diag = errors.Diag;
const Error = errors.Error;

pub const RenderPassKey = struct {
    format: vk.Format,
    load_op: vk.AttachmentLoadOp,
    has_depth: bool = false,
    depth_load_op: vk.AttachmentLoadOp = .load,
};

pub const RenderPassCache = struct {
    map: std.AutoHashMapUnmanaged(RenderPassKey, vk.RenderPass) = .empty,

    pub fn getOrCreate(
        self: *RenderPassCache,
        gpa: Allocator,
        dev: *const device_mod.Device,
        raw_key: RenderPassKey,
        diag: *Diag,
    ) Error!vk.RenderPass {
        const key = RenderPassKey{
            .format = raw_key.format,
            .load_op = raw_key.load_op,
            .has_depth = raw_key.has_depth,
            .depth_load_op = if (raw_key.has_depth) raw_key.depth_load_op else .load,
        };
        if (self.map.get(key)) |rp| return rp;

        const attachments = [_]vk.AttachmentDescription{
            .{
                .format = key.format,
                .samples = vk.SampleCount.@"1_bit",
                .loadOp = key.load_op,
                .storeOp = .store,
                .stencilLoadOp = .dont_care,
                .stencilStoreOp = .dont_care,
                .initialLayout = .color_attachment_optimal,
                .finalLayout = .color_attachment_optimal,
            },
            .{
                .format = .d32_sfloat,
                .samples = vk.SampleCount.@"1_bit",
                .loadOp = key.depth_load_op,
                .storeOp = .store,
                .stencilLoadOp = .dont_care,
                .stencilStoreOp = .dont_care,
                .initialLayout = .depth_stencil_attachment_optimal,
                .finalLayout = .depth_stencil_attachment_optimal,
            },
        };
        const color_ref = vk.AttachmentReference{
            .attachment = 0,
            .layout = .color_attachment_optimal,
        };
        const depth_ref = vk.AttachmentReference{
            .attachment = 1,
            .layout = .depth_stencil_attachment_optimal,
        };
        const subpass = vk.SubpassDescription{
            .pipelineBindPoint = .graphics,
            .colorAttachmentCount = 1,
            .pColorAttachments = @ptrCast(&color_ref),
            .pDepthStencilAttachment = if (key.has_depth) &depth_ref else null,
        };
        // Synchronize consecutive render passes targeting unchanged COLOR_ATTACHMENT_OPTIMAL
        // (and DEPTH_STENCIL_ATTACHMENT_OPTIMAL when depth is attached) attachments.
        const depth_stages = vk.PipelineStage.early_fragment_tests_bit | vk.PipelineStage.late_fragment_tests_bit;
        const depth_access = vk.Access.depth_stencil_attachment_read_bit | vk.Access.depth_stencil_attachment_write_bit;
        const dependency = vk.SubpassDependency{
            .srcSubpass = vk.SUBPASS_EXTERNAL,
            .dstSubpass = 0,
            .srcStageMask = vk.PipelineStage.color_attachment_output_bit | (if (key.has_depth) depth_stages else 0),
            .dstStageMask = vk.PipelineStage.color_attachment_output_bit | (if (key.has_depth) depth_stages else 0),
            .srcAccessMask = vk.Access.color_attachment_write_bit | (if (key.has_depth) vk.Access.depth_stencil_attachment_write_bit else 0),
            .dstAccessMask = vk.Access.color_attachment_read_bit | vk.Access.color_attachment_write_bit | (if (key.has_depth) depth_access else 0),
            .dependencyFlags = 0,
        };
        const rp_ci = vk.RenderPassCreateInfo{
            .attachmentCount = if (key.has_depth) 2 else 1,
            .pAttachments = &attachments,
            .subpassCount = 1,
            .pSubpasses = @ptrCast(&subpass),
            .dependencyCount = 1,
            .pDependencies = @ptrCast(&dependency),
        };

        var rp: vk.RenderPass = .null_handle;
        try loader_mod.check(
            dev.disp.vkCreateRenderPass(dev.handle, &rp_ci, null, &rp),
            diag,
            "vkCreateRenderPass",
        );
        errdefer dev.disp.vkDestroyRenderPass(dev.handle, rp, null);

        self.map.put(gpa, key, rp) catch return error.OutOfMemory;
        return rp;
    }

    pub fn deinit(self: *RenderPassCache, gpa: Allocator, dev: *const device_mod.Device) void {
        var it = self.map.valueIterator();
        while (it.next()) |rp| {
            if (rp.* != .null_handle) {
                dev.disp.vkDestroyRenderPass(dev.handle, rp.*, null);
            }
        }
        self.map.deinit(gpa);
    }
};

pub fn createFramebuffer(
    dev: *const device_mod.Device,
    render_pass: vk.RenderPass,
    view: vk.ImageView,
    depth_view: vk.ImageView,
    width: u32,
    height: u32,
    diag: *Diag,
) Error!vk.Framebuffer {
    const attachments = [_]vk.ImageView{ view, depth_view };
    const fb_ci = vk.FramebufferCreateInfo{
        .renderPass = render_pass,
        .attachmentCount = if (depth_view != .null_handle) 2 else 1,
        .pAttachments = &attachments,
        .width = width,
        .height = height,
        .layers = 1,
    };
    var fb: vk.Framebuffer = .null_handle;
    try loader_mod.check(
        dev.disp.vkCreateFramebuffer(dev.handle, &fb_ci, null, &fb),
        diag,
        "vkCreateFramebuffer",
    );
    return fb;
}
