const std = @import("std");
const builtin = @import("builtin");
const errors = @import("deps.zig").errors;

const Error = errors.Error;

/// `struct dma_buf_export_sync_file` of linux/dma-buf.h.
pub const ExportSyncFile = extern struct {
    flags: u32,
    fd: i32,
};

/// `DMA_BUF_SYNC_READ`: the exported fence is that of the writes a read has to wait for.
pub const sync_read: u32 = 1 << 0;

/// `DMA_BUF_IOCTL_EXPORT_SYNC_FILE`, `_IOWR('b', 2, struct dma_buf_export_sync_file)`. The number is
/// the same on every architecture the driver is built for.
pub const ioctl_export_sync_file: u32 = (3 << 30) | (@sizeOf(ExportSyncFile) << 16) | ('b' << 8) | 2;

/// Returns a new sync_file that signals once the writes pending on the DMA-BUF `fd` are done, which
/// the caller owns, or null where the kernel (before Linux 6.0) or `fd` cannot export one.
pub fn exportWriteFence(fd: i32) Error!?i32 {
    if (builtin.os.tag != .linux) return null;
    const linux = std.os.linux;
    var arg = ExportSyncFile{ .flags = sync_read, .fd = -1 };
    while (true) {
        switch (linux.errno(linux.ioctl(fd, ioctl_export_sync_file, @intFromPtr(&arg)))) {
            .SUCCESS => return if (arg.fd >= 0) arg.fd else null,
            .INTR, .AGAIN => continue,
            .MFILE, .NFILE, .NOMEM => return error.OutOfMemory,
            else => return null,
        }
    }
}
