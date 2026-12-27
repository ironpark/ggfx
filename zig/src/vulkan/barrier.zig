const std = @import("std");
const vk = @import("vk.zig");
const device_mod = @import("device.zig");

/// A single image layout transition paired with its source and destination pipeline stage masks.
pub const Transition = struct {
    barrier: vk.ImageMemoryBarrier,
    src_stage: vk.Flags,
    dst_stage: vk.Flags,
};

/// Builds a color-image layout transition barrier and stage masks.
///
/// For swapchain acquire transitions:
/// - `old_layout == .undefined` with `is_swapchain_acquire == true` uses
///   `COLOR_ATTACHMENT_OUTPUT_BIT` as `src_stage`, matching `pWaitDstStageMask` on the
///   acquire semaphore wait so drivers can discard prior compression metadata cleanly.
/// - `old_layout == .present_src_khr` also uses `COLOR_ATTACHMENT_OUTPUT_BIT` instead of
///   `BOTTOM_OF_PIPE_BIT` to match `pWaitDstStageMask`.
pub fn colorTransition(
    vk_img: vk.Image,
    old_layout: vk.ImageLayout,
    new_layout: vk.ImageLayout,
    is_swapchain_acquire: bool,
) Transition {
    const src: struct { stage: vk.Flags, access: vk.Flags } = switch (old_layout) {
        .undefined => .{
            .stage = if (is_swapchain_acquire)
                vk.PipelineStage.color_attachment_output_bit
            else
                vk.PipelineStage.top_of_pipe_bit,
            .access = 0,
        },
        .transfer_dst_optimal => .{
            .stage = vk.PipelineStage.transfer_bit,
            .access = vk.Access.transfer_write_bit,
        },
        .transfer_src_optimal => .{
            .stage = vk.PipelineStage.transfer_bit,
            .access = vk.Access.transfer_read_bit,
        },
        .shader_read_only_optimal => .{
            .stage = vk.PipelineStage.fragment_shader_bit,
            .access = vk.Access.shader_read_bit,
        },
        .color_attachment_optimal => .{
            .stage = vk.PipelineStage.color_attachment_output_bit,
            .access = vk.Access.color_attachment_write_bit,
        },
        .present_src_khr => .{
            .stage = vk.PipelineStage.color_attachment_output_bit,
            .access = 0,
        },
        else => .{
            .stage = vk.PipelineStage.all_commands_bit,
            .access = vk.Access.memory_write_bit,
        },
    };

    const dst: struct { stage: vk.Flags, access: vk.Flags } = switch (new_layout) {
        .transfer_dst_optimal => .{
            .stage = vk.PipelineStage.transfer_bit,
            .access = vk.Access.transfer_write_bit,
        },
        .transfer_src_optimal => .{
            .stage = vk.PipelineStage.transfer_bit,
            .access = vk.Access.transfer_read_bit,
        },
        .shader_read_only_optimal => .{
            .stage = vk.PipelineStage.fragment_shader_bit,
            .access = vk.Access.shader_read_bit,
        },
        .color_attachment_optimal => .{
            .stage = vk.PipelineStage.color_attachment_output_bit,
            .access = vk.Access.color_attachment_read_bit | vk.Access.color_attachment_write_bit,
        },
        .present_src_khr => .{
            .stage = vk.PipelineStage.bottom_of_pipe_bit,
            .access = 0,
        },
        else => .{
            .stage = vk.PipelineStage.all_commands_bit,
            .access = vk.Access.memory_read_bit | vk.Access.memory_write_bit,
        },
    };

    return .{
        .barrier = .{
            .srcAccessMask = src.access,
            .dstAccessMask = dst.access,
            .oldLayout = old_layout,
            .newLayout = new_layout,
            .image = vk_img,
            .subresourceRange = .{
                .aspectMask = vk.ImageAspect.color_bit,
                .baseMipLevel = 0,
                .levelCount = 1,
                .baseArrayLayer = 0,
                .layerCount = 1,
            },
        },
        .src_stage = src.stage,
        .dst_stage = dst.stage,
    };
}

/// Builds a depth-image layout transition barrier and stage masks.
pub fn depthTransition(
    vk_img: vk.Image,
    old_layout: vk.ImageLayout,
    new_layout: vk.ImageLayout,
) Transition {
    return .{
        .barrier = .{
            .srcAccessMask = 0,
            .dstAccessMask = vk.Access.depth_stencil_attachment_read_bit | vk.Access.depth_stencil_attachment_write_bit,
            .oldLayout = old_layout,
            .newLayout = new_layout,
            .image = vk_img,
            .subresourceRange = .{
                .aspectMask = vk.ImageAspect.depth_bit,
                .baseMipLevel = 0,
                .levelCount = 1,
                .baseArrayLayer = 0,
                .layerCount = 1,
            },
        },
        .src_stage = vk.PipelineStage.top_of_pipe_bit,
        .dst_stage = vk.PipelineStage.early_fragment_tests_bit | vk.PipelineStage.late_fragment_tests_bit,
    };
}

/// Emits a slice of image memory barriers in a single `vkCmdPipelineBarrier` call.
pub fn emitImageBarriers(
    dev: *const device_mod.Device,
    cb: vk.CommandBuffer,
    src_stage: vk.Flags,
    dst_stage: vk.Flags,
    barriers: []const vk.ImageMemoryBarrier,
) void {
    if (barriers.len == 0) return;
    dev.disp.vkCmdPipelineBarrier(
        cb,
        src_stage,
        dst_stage,
        0,
        0,
        null,
        0,
        null,
        @intCast(barriers.len),
        barriers.ptr,
    );
}

/// Fixed-capacity stack batcher for coalescing multiple `vk.ImageMemoryBarrier`s into a
/// single `vkCmdPipelineBarrier` call with unioned source and destination stage masks.
pub fn ImageBarrierBatch(comptime capacity: usize) type {
    return struct {
        barriers: [capacity]vk.ImageMemoryBarrier = undefined,
        len: usize = 0,
        src_stage: vk.Flags = 0,
        dst_stage: vk.Flags = 0,

        pub fn push(self: *@This(), t: Transition) void {
            std.debug.assert(self.len < capacity);
            self.barriers[self.len] = t.barrier;
            self.len += 1;
            self.src_stage |= t.src_stage;
            self.dst_stage |= t.dst_stage;
        }

        pub fn flush(self: *@This(), dev: *const device_mod.Device, cb: vk.CommandBuffer) void {
            emitImageBarriers(dev, cb, self.src_stage, self.dst_stage, self.barriers[0..self.len]);
            self.len = 0;
            self.src_stage = 0;
            self.dst_stage = 0;
        }
    };
}
