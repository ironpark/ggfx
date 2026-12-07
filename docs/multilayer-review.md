# `ggfx` 다층 코드 리뷰 보고서

> **기준 커밋**: `d595640fc` · **검토 방식**: 4개 아키텍처 계층 전수 정적 리뷰 후 독립 리뷰어(`astra`, `opus`) 교차 검증 및 소스/스펙 대조 완료 (GPU 실기 테스트·벤치마크 미실행).

```mermaid
flowchart TD
    L1["Layer 1: 공개 API · host · remote · vector · render"]
    L2["Layer 2: atlas · graphicscommand · graphics(SIMD) · shader · packing"]
    L3["Layer 3: Go GPU 드라이버 (OpenGL · Metal · DX11/12 · zigdriver)"]
    L4["Layer 4: Zig 네이티브 드라이버 (Core · Metal · Vulkan · DX12)"]
    L1 --> L2 --> L3 --> L4
```

---

## 최우선 조치 요약 (Top Impact · 교차 검증 확정)

| 구분 | 심각도 | 계층 | 핵심 이슈 | 위치 |
|---|---|---|---|---|
| **버그** | 최우선 | L2 | `atlas.DrawExternally`가 `bufferedWritePixelsArgs`를 플러시하지 않아 과거 픽셀이 외부 렌더 결과를 덮어씀 | [atlas/external.go](../internal/atlas/external.go#L46-L65) |
| **버그** | 최우선 | L2 | `commandQueueManager.flush`가 `drainAsyncErr()` 조기 반환 시 `ReadPixels`/`RunExternal` 명령을 `c.current`에 방치(호출자 반환 후 실행·레이스) | [commandqueue.go](../internal/graphicscommand/commandqueue.go#L832-L853) |
| **버그** | 최우선 | L3 | Metal `CVDisplayLink` idle-stop 경합 및 대기 중(500ms 초과·절전·해제) `fence.wait()` 영구 정지 | [view_macos.go](../internal/graphicsdriver/metal/view_macos.go#L83-L111) |
| **버그** | 높음 | L4 | DX12 `endBatch(.present)`가 VSync 블로킹 `Present()` 동안 `surfaces_lock` 보유 → 창 스레드 메시지 처리와 데드락 가능 | [dx12/backend.zig](../zig/src/dx12/backend.zig#L706-L728) |
| **버그** | 높음 | L1 | `theLevelsRegistry` ABA 레이스로 살아 있는 이미지의 유휴 mipmap이 sweep에서 누락 | [render/image.go](../internal/render/image.go#L105-L160) |
| **버그** | 높음 | L4 | Zig Vulkan `ensureSwapchain` 부분 초기화 실패 시 이중 파괴 및 불완전 스왑체인 공개 | [vulkan/swapchain.zig](../zig/src/vulkan/swapchain.zig#L300-L371) |
| **버그** | 높음 | L4 | Zig Metal 리사이즈 시 기존 `drawable`/`chained`/`Kept` 미폐기 및 `abortBatch()`의 `surf.cleared` 미복원 | [metal/backend.zig](../zig/src/metal/backend.zig#L380-L395), [metal/surface.zig](../zig/src/metal/surface.zig#L315-L330) |
| **버그** | 높음 | L2·L3 | `disposeShaderCommand.Exec` nil 역참조, OpenGL `context.reset()` `initOnce` 에러 삼킴, `zigdriver` 실패 배치의 미실행 `OpNewImage` 핸들 불일치 | [command.go](../internal/graphicscommand/command.go#L397), [opengl/context.go](../internal/graphicsdriver/opengl/context.go#L186-L197) |
| **메모리** | 높음 | L4 | Vulkan 256B `dummy_ubo_buf`가 `dedicated_hint=false`로 **64 MiB** `HOST_VISIBLE` 블록 단독 점유 (1줄 수정으로 즉시 절감) | [vulkan/descriptors.zig](../zig/src/vulkan/descriptors.zig#L356-L364) |
| **메모리** | 높음 | L2 | `atlas.Image.allocate`가 다른 기존 페이지의 빈 공간을 확인하기 전에 첫 페이지를 바로 2배 확장+전체 blit | [atlas/image.go](../internal/atlas/image.go#L1060-L1078) |
| **성능** | 높음 | L3 | `zigdriver` 업로드 아레나 획득 실패 1회 후 `sharedUploadArena`가 프로세스 종료까지 영구 비활성화 | [zigdriver/graphics.go](../internal/graphicsdriver/zigdriver/graphics.go#L244-L257) |

---

## 1. 버그 · 동시성 · 안전성 (Bugs & Correctness)

### Layer 1 (공개 API · `vector` · `render` · `remote`)
1. **[높음] `theLevelsRegistry` ABA 레이스로 살아 있는 이미지의 유휴 mipmap sweep 누락** — [render/image.go](../internal/render/image.go#L105-L160)
   - `dropUnusedMipmapLevels`가 `img.inLevelsRegistry = false`로 내리고 `img.mu`를 해제한 뒤 `r.m`을 다시 잡기 전, 다른 고루틴이 `registerLevels()`로 재등록(`inLevelsRegistry = true`, `r.imgs[p] = struct{}{}`)하면 155행의 무조건 `delete(r.imgs, p)`가 새 등록을 지워버립니다. 약한 참조이므로 `Dispose`/`Deallocate`/GC 시 회수되지만, 살아 있는 이미지의 유휴 mipmap은 수명 내내 sweep에서 빠집니다.
   - **개선 및 주의**: `registerLevels`가 `img.mu → r.m` 락 순서를 사용하므로, `img.mu` 구간 안에서 `r.m`을 잡고 삭제하거나(`r.m → img.mu` 역순은 데드락), `r.imgs`를 `map[weak.Pointer[Image]]uint64`(세대 번호)로 관리해 일치할 때만 삭제.
2. **[높음] `vector.atlas.layout`이 `ggfx.MaxImageSize()` 상한을 무시** — [vector/atlas.go](../vector/atlas.go#L132-L156)
   - 장치 제한 대신 화면 크기 기반 상한(`max(4093, w, h)`)을 사용해, 5K Retina(`5120×2880`) + AA처럼 큰 경로가 8192 제한 GPU를 넘기면 실제 패닉이 가능합니다. 작은 경로만 그리면 실제 backing은 내용 크기만큼만 할당되지만(400 MiB는 `10240²` RGBA 가득 찼을 때의 상한급), 단순 clamp 시 경로가 잘리므로 타일링 분할이 필요합니다.
3. **[중간] `scaleMipmapRegion` 바닥 나눗셈으로 서브이미지 경계 절단 및 빈 사각형 반환** — [render/mipmap.go](../internal/render/mipmap.go#L146-L181)
   - 함수 수준에서 `r.Max.X >> level` 내림과 빈 `Rect` 반환이 실제로 가능합니다. 호출부에 최소 1칸 보정과 짧은 변 기준 레벨 제한이 있으며, mip 자체도 floor 크기이므로 단순 `ceil(Max)`만으로는 홀수 끝 texel을 복원하지 못합니다(샘플링 경계 설계와 함께 보정 필요).
4. **[중간] `stencilCache.alloc`가 할당 가능 여부 사전 판별 없이 비고정 페이지 전체 축출** — [vector/stencilcache.go](../vector/stencilcache.go#L186-L299)
   - 현재 플러시에 고정(`pg.flush == c.flush`)된 페이지 합계 + `neededBytes > stencilCacheMaxBytes`일 때, 비고정 victim들을 전부 축출한 뒤 결국 `nil`을 반환합니다. 고정 페이지 보존·초대형 사전 거절·transient 폴백이 있어 정확성 결함보다는 캐시 적중률(churn) 문제입니다.
5. **[중간] `internal/render` 종료 후 호출 및 `Surface.Screen(0, 0)` 방어 부재** — [render/render.go](../internal/render/render.go#L103-L158), [render/surface.go](../internal/render/surface.go#L67-L94)
   - `Init` 단회·종료 후 렌더 금지 계약이 전제되어 있으나, `Terminate()` 이후 `driver`가 `nil`로 초기화되지 않고 `Flush`/`BeginFrame`/`DrawExternally`와 `Surface.Screen`의 상태·크기(`<= 0`) 검증이 비어 있습니다.
6. **[낮음~중간] 기타 Layer 1 정합성 결함**
   - [remote/remote.go](../remote/remote.go#L240-L289): 수동 `Retire()`와 자동 완료 카운터를 혼용할 때 `lastRetiredFrame`이 동기화되지 않아 예산을 조기 반환(자동 전용 경로에서는 중복 방지, 실제 GPU 이중 해제는 아님).
   - [drawimages.go](../drawimages.go#L75-L103), [image_draw.go](../image_draw.go#L118), [shader.go](../shader.go#L91-L122): 단일 `DrawImage`의 `nil` 입력, mipmap 폴백 시 뒤쪽 원소 미검사, 잘못된 enum 인덱싱에 대한 입력 진단 보강 필요(`DrawImages` 자체 `nil` 가드는 이미 존재).
   - [image_pixels.go](../image_pixels.go#L197-L266): `At`/`RGBA64At`에서 `copyCheck`·`updateAccessTime` 누락; `Set`이 범위 밖 좌표에서도 `flushPending()` 호출(픽셀 손상은 없음).
   - [vector/util.go](../vector/util.go#L59-L165): 비-AA `FillCircle`이 `0 < r <= 2/π`에서 삼각형 0개를 생성하며, 비-AA `StrokeLine`/`StrokeRect`의 `<= 0` 검사가 `NaN` 두께를 통과시킴(AA 경로는 유한 폭 검사 존재).

### Layer 2 (`atlas` · `graphicscommand` · `graphics` · `shader`)
1. **[최우선] `atlas.DrawExternally`의 `bufferedWritePixelsArgs` 미플러시** — [atlas/external.go](../internal/atlas/external.go#L46-L65), [render/external.go](../internal/render/external.go#L58)
   - `render`의 CPU writeback(`atlas.writePixels`)과 deferred flush 이후에도 `graphicscommand.Image.bufferedWritePixelsArgs`에 픽셀 쓰기가 쌓여만 있고([graphicscommand/image.go](../internal/graphicscommand/image.go#L340)), `RunExternal`이 이를 먼저 제출하지 않습니다. 결과적으로 외부 렌더(`f`) 실행 후 다음 드로우/읽기 시 과거 픽셀이 외부 렌더 결과를 덮어씁니다.
   - **개선**: `RunExternal` 실행 전 대상 이미지에 한해 `flushBufferedWritePixels()`를 같은 큐에 enqueue.
2. **[최우선] `commandQueueManager.flush`의 `drainAsyncErr()` 조기 반환 시 동기 명령 잔류** — [commandqueue.go](../internal/graphicscommand/commandqueue.go#L832-L853)
   - `ReadPixels` / `RunExternal`이 호출자 버퍼/콜백을 담은 명령을 `c.current`에 넣은 뒤 `flush()`가 이전 `asyncErr`로 `c.current` 교체 없이 조기 반환하면, 명령이 그대로 남아 **호출자가 이미 에러를 받고 반환한 이후** 다음 플러시에서 실행됩니다. Go GC상 UAF는 아니나, 호출자 버퍼에 대한 지연 쓰기(데이터 레이스) 및 `Replayer.mu` 보호 밖에서의 외부 콜백 지연 실행이 실제로 발생합니다.
   - **개선 및 주의**: 조기 반환 시 앞선 명령·generation·정리 콜백 및 남아 있던 명령의 `ManagedBytes`/`readPixels` 버퍼 정리 정책을 함께 정의해야 함.
3. **[높음] `disposeShaderCommand.Exec` 및 `writePixelsCommand`/`readPixelsCommand`의 nil 역참조** — [command.go](../internal/graphicscommand/command.go#L292-L399)
   - `Begin()` 또는 생성 실패로 드라이버 객체 생성 명령이 빠진 뒤 후속 큐 실행/GC cleanup 시 `c.target.shader.Dispose()`가 nil 패닉을 유발합니다. dispose는 `!= nil` 가드, read/write는 명시적 에러 반환이 필요합니다.
4. **[낮음] 기타 Layer 2 경미 결함**
   - [atlas/image.go](../internal/atlas/image.go#L294-L426): `ensureIsolatedFromSource`/`putOnSourceBackend` 내부 복사 중 임시 객체가 `imagesUsedAsDestination`/`imagesToPutOnSourceBackend`에 기록되나, 다음 `BeginFrame`에서 `backend == nil` 검사 후 정리되어 영구 오염이나 이중 해제는 없음.
   - [commandqueue.go](../internal/graphicscommand/commandqueue.go#L733-L744): `UniformBufferBytes()`가 `c.current`를 락 없이 읽음(현 호출처는 `host` 테스트뿐).
   - [atlas/image.go](../internal/atlas/image.go#L674-L678): `DiscardDeferred()`가 GC cleanup까지 폐기하나 [host/host.go](../host/host.go#L246-L251)에 프레임 미시작 프로세스 전용으로 문서화된 계약.

### Layer 3 (Go GPU 드라이버)
1. **[최우선] Metal `CVDisplayLink` 대기 영구 정지 (2가지 경로)** — [view_macos.go](../internal/graphicsdriver/metal/view_macos.go#L83-L111), [displaylink_macos.go](../internal/graphicsdriver/metal/displaylink_macos.go#L73-L103)
   - **경로 A (`AfterFunc.Reset` 경합)**: 이미 실행을 시작한 `stopIdleDisplayLink()` 콜백은 `Reset()`으로 취소되지 않으며 최신 활동/대기자 확인이 없어, 미소비 tick이 없는 상태에서 `waitForDisplayLinkOutputCallback()`이 락을 푼 직후 링크를 멈춰 `v.fence.wait()`가 영구 정지할 수 있습니다.
   - **경로 B (500ms 초과 대기·절전·해제)**: 타이머 `Reset`이 진입 시점에만 일어나므로 디스플레이 절전 등으로 콜백이 500ms 이상 멈추면 대기 중에 `stopIdleDisplayLink()`가 링크를 중단시키고 아무도 `v.fence`를 깨우지 않습니다. `releaseDisplayLink()` 역시 `fence.advance`를 호출하지 않습니다.
   - **개선**: `linkMu`를 wait 전체에 보유하지 않으면서 활성 waiter 카운트 중에는 idle stop을 건너뛰고, stop/release/기동 실패 시 대기를 깨우는 취소 가능한 동기화로 교체.
2. **[높음] OpenGL `context.reset()` `sync.Once`가 `LoadFunctions()` 실패를 삼킴** — [opengl/context.go](../internal/graphicsdriver/opengl/context.go#L186-L218)
   - 1회 실패 후 동일 컨텍스트 재호출 시 `initOnce`가 건너뛰어져 지역 `err == nil`로 진행하며, 미로드된 null FFI 함수 포인터를 호출할 수 있습니다(`initErr`를 구조체에 보관해 반환하거나 실패 시 재시도 허용 필요).
3. **[높음] `zigdriver` 배치 실패 시 미실행 `OpNewImage`로 인한 Go↔Zig 핸들 불일치** *(교차 검증 신규 발견)* — [zigdriver/graphics.go](../internal/graphicsdriver/zigdriver/graphics.go#L447-L503), [replayer.zig](../zig/src/replayer.zig#L150-L179)
   - `requeuePendingDisposals()`의 dispose 재시도는 네이티브가 `UnknownHandle`을 멱등 처리하므로 문제가 아닙니다. 진짜 영구 실패 경로는 반대쪽인 **생성 명령(`OpNewImage` 등)**입니다: 배치가 생성 명령 실행 전에 실패하면 Go는 해당 핸들이 유효하다고 간주하지만 네이티브에는 존재하지 않아, 이후 그 핸들을 참조하는 배치가 계속 `StatusErrUnknownHandle`로 실패합니다.
4. **[중간] DX12 다중 창 부분 `presentDesktop()` 실패 시 `backBufferIndex` 탈동기화** — [graphics12_windows.go](../internal/graphicsdriver/directx/graphics12_windows.go#L1028-L1056)
   - 다중 창 중 2번째 창 `Present` 실패(device-removed 등) 후 계속 진행할 경우 앞선 창의 `backBufferIndex`가 갱신되지 않습니다.
   - *(참고: `graphics12_windows.go:1634` 빈 geometry OOB는 정상 `graphicscommand`가 매 draw 묶음 직전 `SetVertices`를 보장하므로, 직접 드라이버 오용이나 인덱스 0개 draw가 배치 선두에 올 때로 한정되는 낮은 위험입니다.)*
5. **[낮음] 기타 Layer 3 결함**
   - [metal/shader_darwin.go](../internal/graphicsdriver/metal/shader_darwin.go#L62-L72), [opengl/image.go](../internal/graphicsdriver/opengl/image.go#L60-L73): raw 드라이버 객체 이중 `Dispose()` 비멱등(공개 API는 멱등 가드 존재), Metal `Shader.Dispose()` 시 `rceState.pipeline` 포인터 ABA 가능성(encoder 종료 시 초기화).
   - [metal/view_macos.go](../internal/graphicsdriver/metal/view_macos.go#L118-L163): 비동기 non-present flush와 `dropDrawables()`의 `SetDrawableSize(1,1)`가 겹쳐 크기·표시 순서 글리치 가능(`presentedHandler` UAF 주장은 ObjC 블록 retain으로 근거 없음).

### Layer 4 (Zig 네이티브 드라이버)
1. **[높음] DX12 `endBatch(.present)`가 VSync 블로킹 `Present()` 동안 `surfaces_lock` 보유 → 데드락 가능** *(교차 검증에서 동시성 버그로 승격)* — [dx12/backend.zig](../zig/src/dx12/backend.zig#L706-L728)
   - 렌더 스레드가 VSync 블로킹 `Present()` 동안 `surfaces_lock`을 쥔 상태에서, 메인 스레드의 `setWindowState`/`newSurface`가 이 락을 대기하고 DXGI가 창 스레드 메시지 처리를 기다리면 **교착(deadlock)**이 발생할 수 있습니다.
   - **개선**: 락 아래에서 수명이 보장된 스왑체인 스냅샷만 확보한 뒤 락을 풀고 `Present()` 호출.
2. **[높음] Zig Metal 리사이즈 시 기존 `drawable`/`chained`/`Kept` 미폐기** *(교차 검증 신규 발견)* — [metal/backend.zig](../zig/src/metal/backend.zig#L528-L551), [metal/surface.zig](../zig/src/metal/surface.zig#L144-L330)
   - `newScreenImage`가 치수만 갱신하고 기존 미표시 drawable을 버리지 않으며, `acquireTexture`가 기존 텍스처가 있으면 크기 검사 없이 그대로 반환합니다. Go Metal 구현([graphics_darwin.go](../internal/graphicsdriver/metal/graphics_darwin.go#L426-L484))처럼 리사이즈·스크린 폐기·acquire 시 크기 불일치 drawable을 명시적으로 폐기해야 합니다.
3. **[높음] Zig Vulkan `ensureSwapchain` 부분 초기화 실패 시 이중 파괴 및 불완전 스왑체인 공개** — [vulkan/swapchain.zig](../zig/src/vulkan/swapchain.zig#L209-L371)
   - `render_sems.append` OOM 시 이미 등록된 image view/framebuffer가 `errdefer`와 `deinit`에서 이중 파괴될 수 있으며, 더 큰 문제는 새 스왑체인과 `needs_recreate = false`를 구성 완료 전에 공개해 실패 후 부분 배열을 재사용할 수 있다는 점입니다. 두 배열을 사전 reserve하고 완성 후 원자적으로 교체해야 합니다.
4. **[중간~높음] Zig Vulkan `memory.zig:308` 정렬 분할 OOM 시 free-list suffix 영구 유실** *(교차 검증 신규 발견)* — [vulkan/memory.zig](../zig/src/vulkan/memory.zig#L308)
   - 정렬 때문에 free region을 두 조각으로 나눌 때 `insert` 성공 전에 기존 항목을 먼저 덮어써, OOM 시 재사용 가능한 suffix 영역이 free-list에서 영구 사라집니다. 용량 사전 예약(`ensureUnusedCapacity`) 후 변경 필요.
5. **[중간~높음] Zig Metal `abortBatch()`의 `surf.cleared` 등 surface 상태 미복원** — [metal/backend.zig](../zig/src/metal/backend.zig#L380-L395), [metal/surface.zig](../zig/src/metal/surface.zig#L179-L340)
   - 배치 실패로 미커밋 `self.cb`를 폐기할 때 `surf.cleared = true` 등을 되돌리지 않아, 폐기된 CB가 최초 clear/복사를 기록했었다면 다음 배치가 `.load`로 잘못된 픽셀을 로드합니다. 단, drawable/sc.drawing은 다음 present/teardown이 회수하므로 영구 고아화는 아니며, 이미 `intermediate`로 커밋된 내용은 무효화하지 않도록 주의해야 합니다. `layer_surface.zig:44`의 `setDrawableSize(1,1)`은 layer 경로의 일시적 표시 순서 문제입니다.
6. **[중간] Zig DX12 `SwapChain.resize()` 실패 시 `back_buffers` null 잔류 패닉** — [dx12/swapchain.zig](../zig/src/dx12/swapchain.zig#L249-L316)
   - `releaseBackBuffers()` 먼저 호출 후 `ResizeBuffers`가 실패(대개 device-removed)하면 `back_buffers`가 모두 `null`로 남아, 에러를 무시하거나 재사용 시 `currentResource`의 `.?`가 트랩됩니다.
7. **[중간] Core `replayer.zig` 단일 패스 실행 중 실패 시 부분 상태 변이** — [replayer.zig](../zig/src/replayer.zig#L90-L328)
   - 최종 `cmd_count` 검증 전에 명령이 순차 실행되므로, 중간 오류 시 생성된 핸들/상태가 부분 반영될 수 있습니다.
8. **[낮음] 기타 Layer 4 결함**
   - [vulkan/pipeline.zig](../zig/src/vulkan/pipeline.zig#L380-L399): `purgeShaderPipelines` OOM 시 `fetchRemove` 후 `deferred.append(...) catch {}`로 소량 `VkPipeline` 누수(제거 전 `ensureUnusedCapacity`로 해결).
   - [errors.zig](../zig/src/errors.zig#L93-L104): 1024B 초과 에러 메시지 임의 절단(고정 Zig 0.17.1 `fixedDrain` 동작상 미초기화 스택 유출은 아님).
   - [metal/backend.zig](../zig/src/metal/backend.zig#L672-L733): 2D 텍스처 업로드 시 `sourceBytesPerImage = 0` Apple API 규약 위반(`row_pitch_alignment = 0`이라 실제 GPU OOB는 아님).
   - [sync.zig](../zig/src/sync.zig#L124-L158): `CLOCK_REALTIME` 역행 시 타임아웃 연장(무한 대기 아님, `pthread` 기본 clock과 일치) 및 `clock_gettime` 에러 무시; monotonic 전환 시 조건변수 clock과 함께 변경 필요.

---

## 2. CPU / GPU 성능 최적화 (Performance)

### 높은 효과 (High Impact)
1. **[L3] `zigdriver` 1회 할당 실패 시 `sharedUploadArena` 영구 비활성화** — [zigdriver/graphics.go](../internal/graphicsdriver/zigdriver/graphics.go#L237-L257)
   - 256 MiB 초과 업로드([upload_arena.zig](../zig/src/upload_arena.zig#L7))나 일시적 아레나 획득 실패로 `g.shared.clear()`(`enabled = false`)가 되면 같은 `Graphics` 수명 내 재획득하지 않아 이후 업로드가 Go 힙 복사 경로로 고정됩니다. 살아 있는 slot payload가 없는 프레임 경계에서 재획득하도록 개선 필요.
2. **[L4] Vulkan `writePixels` 영역마다 `TRANSFER→TRANSFER` 배리어 삽입 & 1영역씩 복사** — [vulkan/backend.zig](../zig/src/vulkan/backend.zig#L1434-L1523)
   - 같은 호출의 비어 있지 않은 50개 글리프 업로드 시 49개의 파이프라인 배리어와 50회 `vkCmdCopyBufferToImage`가 발생합니다.
   - **회귀 주의**: Vulkan 스펙상 단일 복사 명령 내 대상 영역은 겹치면 안 되므로, **같은 소스 `VkBuffer`·같은 dst에서 겹치지 않는 영역만** 통합하고 겹침(WAW) 순서와 ring buffer 교체 경계를 보존해야 합니다.
3. **[L4] Vulkan/DX12 프레임 슬롯 펜스 대기의 `endBatch` → `beginBatch` 이동** — [vulkan/backend.zig](../zig/src/vulkan/backend.zig#L897-L1049), [dx12/backend.zig](../zig/src/dx12/backend.zig#L638-L742)
   - 현재 프레임 종료 시점에 다음 재사용 슬롯을 대기합니다. 단, non-present flush는 이미 비동기 실행이 가능하므로 대기 총량 감소는 워크로드에 따라 다르며, 이동 시 **프레임당 1회 가드(`.intermediate` 중복 대기 금지)**와 **배치 사이 네이티브 호출(`acquireUploadArena` → `retireSharedChunk`, DX12 resize)의 미초기화 슬롯 접근 방지**가 필수입니다.
4. **[L3] Go DX12 Descriptor Table CBV → Root CBV 전환** — [pipeline12_windows.go](../internal/graphicsdriver/directx/pipeline12_windows.go#L303-L483)
   - 바뀐 CBV 테이블마다 2회 `CreateConstantBufferView` 및 디스크립터 소모(6-descriptor 모델의 1/3)를 제거할 수 있습니다.
   - **회귀 주의**: Go 3D 셰이더는 vertex stage에서도 `b1`을 읽으므로 Zig의 pixel-only `b1` 가시성을 복제하면 안 되며, 정렬·GPU 수명을 유지해야 합니다(슬라이스→배열은 동일 syscall 경로에서 힙 회피가 자동 보장되지 않으므로 벤치마크 검증 필요).
5. **[L3] Go Metal 패스당 `MTLRenderPassDescriptor` ObjC 할당 & 반복 `objc_msgSend`** — [metal/graphics_darwin.go](../internal/graphicsdriver/metal/graphics_darwin.go#L484-L623), [mtl_darwin.go](../internal/graphicsdriver/metal/mtl/mtl_darwin.go#L1035-L1065)
   - 매 패스 ObjC descriptor 생성/해제 및 불변 `MTLBuffer.Length()`/`Contents()` 반복 FFI 조회 제거 가능.
   - **회귀 주의**: descriptor 재사용 시 이전 color/depth/stencil 첨부와 load/store 상태를 완전히 초기화해야 하며, `snapshotSurfaces()`의 동시성 분리 역할은 유지해야 합니다.
6. **[L1] 3D `DrawTrianglesShader` 불필요한 초기 정점 스크래치 복사** — [image_draw.go](../image_draw.go#L559-L578)
   - 3D 경로는 정점을 in-place 수정하지 않는데도 스크래치 버퍼에 먼저 복사합니다(`16 MiB`는 풀 보관 한도). out-of-frame clone 및 queue 소유 복사는 보존하면서 초기 스크래치 복사만 제거 가능.

### 중간 / 워크로드 의존 효과 (Medium Impact)
- **[L1]** `vector.fillPaths` 루프 순서([vector/fill.go](../vector/fill.go#L349-L429)): 복수 타겟에 직선/곡선 패스가 모두 있을 때 렌더 타겟 전환 감소(단일 타겟·직선 전용에서는 효과 없음; 비배치 경로 scissor/cover 순서 유지).
- **[L1]** `Image.Deallocate()` 직전 `flushPending()`([image.go](../image.go#L175)): 폐기 직전 벡터 래스터화 생략 가능. 단, 단순 `clearPending()` 치환은 금지이며 `theFillPathM` 하에서 원본/subimage 공유 소유권 확인 및 `fillPathsState` 풀 반환을 유지해야 함.
- **[L2]** `prependPreservedUniforms` 7-bit 마스크([commandqueue.go](../internal/graphicscommand/commandqueue.go#L518-L591)): merge fast path에서는 이미 생략되며, slow path 적용 시 `uint32sBuffer.alloc`([commandqueue.go](../internal/graphicscommand/commandqueue.go#L860-L869))이 0 초기화를 하지 않으므로 **미사용 영역 명시적 0 채움(또는 비교 범위 제한)** 없이는 `sameInternal`과 드라이버 버전 캐시가 깨짐.
- **[L2]** `shader.Program.AppendUniforms` reflect 패스트패스([shader/uniforms.go](../internal/shader/uniforms.go#L44-L77), typed `PutUniform` 병행); `appendIndices` 단일 패스화([commandqueue.go](../internal/graphicscommand/commandqueue.go#L150-L158), SIMD 경로 보존); `OSThread.Call` 완료 프로토콜 개선([thread.go](../internal/thread/thread.go#L109-L145), close한 채널은 풀 재사용 불가).
- **[L3]** OpenGL `WritePixels` `glFinish()`([opengl/image.go](../internal/graphicsdriver/opengl/image.go#L171-L183)): 미처리 draw 이후 첫 비어 있지 않은 write에서만 실행되며 기존 드라이버 순서 버그(#211, #593, #3487) 워크어라운드이므로 **일괄 제거 금지** — 해당 텍스처가 대기 중인 draw에서 쓰였을 때만 동기화하도록 축소하는 방향만 안전.
- **[L4]** Vulkan `endRenderPass` 캐시 유지([vulkan/backend.zig](../zig/src/vulkan/backend.zig#L574-L586), CB 교체·pipeline 호환성·extent/scissor 재설정 주의); Metal `setVertices` 버퍼 풀 2회 스캔 → `uploadSpace` 서브할당([metal/backend.zig](../zig/src/metal/backend.zig#L421-L444), VB/IB 오프셋·GPU 가독 수명·정렬 반영).

### 낮은 효과 (Low Impact · 프로파일링 후 결정)
- **[L2]** `drawQuads` SIMD 미발동([atlas/quads.go](../internal/atlas/quads.go#L89-L148)) & `touchedSet` 1024 초과([touched.go](../internal/graphicscommand/touched.go#L76-L111)): 쿼드마다 `src` 원점이 달라 묶으려면 dst 일괄 SIMD + src 개별 처리로 API를 분리해야 하며, `touchedSet`은 1025번째부터 64×64 그리드 보수적 폴백으로 정확성 문제 없이 호이스팅 효율만 소폭 저하.
- **[L2]** `consolidatePages` 그룹 할당([atlas/compact.go](../internal/atlas/compact.go#L141-L176)): 적격 페이지가 있을 때만 구성되며 재사용 시 stale backend 포인터 clear 필요.
- **[L2]** `ManagedBytes` 미반납([graphicscommand/image.go](../internal/graphicscommand/image.go#L237)): 누수가 아닌 풀 재사용 기회 손실(이미 `Take`한 바이트 중복 반납 금지).

---

## 3. 메모리 사용량 · 누수 · 단편화 (Memory Footprint)

1. **[L4·높음] Vulkan 256B `dummy_ubo_buf`가 64 MiB 블록 단독 점유** — [vulkan/descriptors.zig](../zig/src/vulkan/descriptors.zig#L356-L364)
   - 현재 allocator 호출처 중 `linear + mapped + non-dedicated`는 이 버퍼뿐이라(upload/readback은 dedicated, 이미지는 non-linear/unmapped) 정상 경로에서 64 MiB 블록(OOM fallback 4 MiB)을 혼자 점유합니다. 증가하는 누수는 아니나 `dedicated_hint = true` 1줄 수정으로 부작용 없이 예약량을 대폭 절감할 수 있습니다.
2. **[L2·높음] `atlas.Image.allocate`가 다른 페이지 여유 공간 확인 전 첫 페이지 2배 확장** — [atlas/image.go](../internal/atlas/image.go#L1060-L1078)
   - 이미 구현된 `page.AllocNoExtend()`([packing.go](../internal/packing/packing.go#L229))로 1차 스캔 후 실패 시에만 `tryAlloc()`(확장+전체 blit)하도록 변경하면 불필요한 대형 아틀라스 증식을 차단합니다. 두 패스에 `source`/`format`/`forbidden`/page 유무 필터와 기존 `owner`/`usedArea` bookkeeping을 동일 적용해야 합니다.
   - *(참고: [atlas/compact.go](../internal/atlas/compact.go#L173-L197)의 사용면적 오름차순 정렬 대상 선택이 단편화를 악화시키는지는 워크로드별 검증이 필요합니다.)*
3. **[L4·중간~높음] Vulkan 빈 비전용 64 MiB 블록 미반환 & Vulkan/DX12 `ReadbackBuffer` 고수위 유지** — [vulkan/memory.zig](../zig/src/vulkan/memory.zig#L320-L371), [vulkan/upload.zig](../zig/src/vulkan/upload.zig#L49-L127), [dx12/upload.zig](../zig/src/dx12/upload.zig#L118-L291)
   - Vulkan 빈 비전용 블록은 `deinit`까지 재사용을 위해 보유합니다(전용 블록은 즉시 반환). Vulkan active upload는 256 MiB 상한이 있고 양쪽 ring 모두 retired를 정리하며 기본 Go 슬롯은 2이지만, `ReadbackBuffer`와 빈 비전용 블록은 스파이크 후 고수위를 유지합니다.
4. **[L1·중간~높음] `render.pixelCache.tiles` & `vector` 스크래치의 `host.Trim()` 미연결** — [render/pixelcache.go](../internal/render/pixelcache.go#L30-L121), [vector/fill.go](../vector/fill.go#L265-L320)
   - `pixelCache`는 작은 이미지에서 1회 `At()`이 최대 16 MiB, 큰 이미지는 `256²` 타일(256 KiB) 단위로 캐시하며(전체 `ReadPixels`는 큰 복사 가능), `draw`/reset/deallocate 전까지 `host.Trim()` 대상이 아닙니다. `vector` 전역 버퍼는 다음 사용 시 recent peak로 축소되고 `fillPathsState`는 `sync.Pool`이지만 유휴 상태 `host.Trim()`에 연결되어 있지 않습니다.
5. **[L3/L4·중간] DirectComposition 1024px 올림 스왑체인 영구 미축소 & DX12 리소스 과다/고수위** — [directx/graphics_windows.go](../internal/graphicsdriver/directx/graphics_windows.go#L570-L595), [dx12/swapchain.zig](../zig/src/dx12/swapchain.zig#L252-L259), [pipeline12_windows.go](../internal/graphicsdriver/directx/pipeline12_windows.go#L100-L150)
   - DComp는 1024px 올림 + 치수별 최대치 보존으로 4K(`3840×2160` → `4096×3072` BGRA8, 48 MiB/장) 1회 후 Go 2장 96 MiB / Zig 3장 144 MiB가 창 축소 후에도 유지됩니다. Go `frameUniforms12`는 retired를 reset 시 해제하고 가장 큰 active 버퍼만 유지합니다.
6. **[L3·낮음~중간] WebGL 전역 `tmpArrayBuffer` 단조 증가** — [gl/buf_js.go](../internal/graphicsdriver/opengl/gl/buf_js.go#L28-L49)
   - 2배 성장 후 축소가 없습니다(OpenGL user UBO는 교체 시 이전 버퍼를 삭제하고 `reset` 시 `sizes = 0`, 1 MiB 한도).
7. **[L4·낮음~중간] Zig `HandleTable` 밀집 `ArrayList(?T)`** — [handles.zig](../zig/src/handles.zig#L14-L51)
   - Go `image`/`shader` ID는 성공적 dispose 후 LIFO 재사용하므로 동시 피크에 비례하지만, `surface` ID([zigdriver/surface.go](../internal/graphicsdriver/zigdriver/surface.go#L118))는 단조 증가해 창 생성/폐쇄가 누적되는 장기 세션에서 `O(누적 surface 수)`로 성장합니다.

---

## 4. 설계 및 아키텍처 개선 (Design & Architecture)

1. **Zig 배치 사전 검증 및 실패한 생성 ID의 Go 측 무효화** — [replayer.zig](../zig/src/replayer.zig#L90-L328), [zigdriver/graphics.go](../internal/graphicsdriver/zigdriver/graphics.go#L447-L503)
   - 구조/개수 사전 검증은 유효하지만 GPU/OOM 오류나 이미 submit된 CB까지 원자적으로 취소하지는 못합니다. recoverable 경계를 명시하고, 배치 실패 시 미실행 생성 ID를 Go 측에서 무효화하는 프로토콜을 함께 도입해야 합니다.
2. **Vulkan `VkPipeline` 캐시 소유권을 `Shader` 단위로 이동** — [vulkan/pipeline.zig](../zig/src/vulkan/pipeline.zig#L370-L399)
   - Metal([metal/backend.zig](../zig/src/metal/backend.zig#L567))처럼 셰이더별 파이프라인 캐시로 전환하면 전역 선형 스캔을 제거할 수 있으며, 제거 전 `ensureUnusedCapacity` 또는 캐시 소유권 이전을 병행해야 OOM 유실까지 해결됩니다.
3. **아틀라스 내부 blit 헬퍼 통합 및 락 경계 명확화** — [atlas/image.go](../internal/atlas/image.go#L294-L426)
   - 기존 `atlas → graphicscommand` 직렬화 경계를 유지하면서 임시 `*atlas.Image` 생성 없이 단일 내부 blit 헬퍼로 통합(backend 격리, src/dst offset, padded rect, buffered writes/touch, cleanup 소유권, render-thread callback 대기 시 mutex 비보유 유지).
4. **전 드라이버 공통 `Closer` 및 `host.Trim()` 미연결 캐시 확장** — [render/render.go](../internal/render/render.go#L150-L253), [commandqueue.go](../internal/graphicscommand/commandqueue.go#L691)
   - 현재 디바이스 `Closer`는 `zigdriver`만 구현합니다. `host.Trim()`은 이미 command queue 정점/인덱스/유니폼과 upload byte pool을 처리하므로, 미연결된 `render.pixelCache`, `vector` CPU 스크래치, command object pool, Zig 빈 블록/`ReadbackBuffer` 축소로 확장(GL 컨텍스트 스레드 수명·dirty tile writeback·GPU fence 완료 보장 필수).
5. **`vector` 전역 락(`theFillPathM`) 분할 및 `whiteImage` 지연 생성** — [vector/fill.go](../vector/fill.go#L94-L320), [vector/util.go](../vector/util.go#L29)
   - 이미지별 큐 분리 시 원본/subimage 공유, `fillPathsState` 풀 재사용, 전역 atlas/cache 직렬화 순서를 유지해야 합니다(`whiteImage`의 GPU backing은 이미 지연 할당됨).
6. **`zigdriver` 3D/Depth 기능 capability 명시화** — [zigdriver/graphics.go](../internal/graphicsdriver/zigdriver/graphics.go#L315-L322), [zigdriver/image.go](../internal/graphicsdriver/zigdriver/image.go#L81)
   - `ClipSpaceDepthZeroToOne()`은 좌표 규약 표시이므로 API 모순은 아니며, `NewDepthImage`/3D 지원 여부를 노출하는 별도 capability 플래그 또는 ABI 확장이 타당합니다.

---

## 5. 교차 검증에서 제외·하향된 오진 목록 (False Positives)

초기 리뷰에서 지적되었으나 `astra`·`opus` 교차 검증과 소스/스펙 대조를 통해 **오진 또는 정상 경로 해당 없음**으로 판명되어 수정 대상에서 제외한 항목입니다.

| 기존 지적 항목 | 판정 | 근거 |
|---|---|---|
| `zigdriver` `requeuePendingDisposals()` 무한 루프 (L3) | **오진** | [replayer.zig](../zig/src/replayer.zig#L165-L179)가 dispose의 `UnknownHandle`을 의도적으로 무시(멱등)하며 재시도 테스트([zigdriver_test.go](../internal/graphicsdriver/zigdriver/zigdriver_test.go#L1476-L1505)) 존재. 함부로 변경 시 멱등 계약 훼손 위험. |
| Vulkan `endBatch(.end_frame)` GPU UAF (L4) | **오진** | `drawn_surfaces.items.len > 0`이면 같은 단일 `graphics_queue`에 제출된 현재 슬롯 펜스를 대기([vulkan/backend.zig](../zig/src/vulkan/backend.zig#L894-L927))하므로 Vulkan 큐 제출 순서상 이전 슬롯 명령 완료가 보장됨. |
| Vulkan `present_src_khr` 배리어 `BOTTOM_OF_PIPE` 해저드 (L4) | **오진** | Khronos 동기화 스펙상 표준 패턴([vulkan/backend.zig](../zig/src/vulkan/backend.zig#L688-L720), [1643-1647](../zig/src/vulkan/backend.zig#L1643-L1647)). |
| Zig `errors.zig` 미초기화 스택 복사 UB (L4) | **오진** | 고정 Zig 0.17.1의 `bufPrint` → `fixedDrain`은 버퍼 끝까지 채운 뒤 실패하므로 미초기화 테일 유출 없음(단순 1024B 절단). |
| DX12 `DXGI_PRESENT_TEST` 치명 첫 프레임 유실 (L4) | **오진/과장** | Zig DX12는 `FLIP_SEQUENTIAL` 전용이라 MS 스펙상 `DXGI_STATUS_OCCLUDED`를 반환하지 않으며, 코드 자체도 MS 표준 occlusion 패턴. |
| Metal `sourceBytesPerImage` GPU OOB (L4) | **오진/과장** | `row_pitch_alignment = 0`([metal/backend.zig](../zig/src/metal/backend.zig#L1211))이라 `bpr * dy == payload_len`으로 버퍼 경계 초과 불가(2D `0` 전달 규약 위반만 사실). |
| `ManagedBytes` 풀 누수·회계 왜곡 (L2) | **오진** | 미반납 버퍼는 GC가 회수하며 `pool.total`은 반납된 버퍼만 계수([bytes.go](../internal/graphics/bytes.go#L45-L60)). 단순 재사용 기회 손실(낮음). |
| `zigdriver` `Close()` 락 누락 / DX12 16-batch 패닉 / DX12 `newScreenImage` 매 프레임 리사이즈 | **오진(계약·실경로 기준)** | `Close`는 렌더 스레드 종료 후 호출 계약, `graphicscommand`는 draw 전 `SetVertices` 보장, `render.Surface.Screen`은 크기 변경 시에만 재생성. |
| Vulkan/DX12 `shader_fragment_reads_internal` 별도 FS 바인딩 생략 | **오진** | VS/FS가 공용 `b0` 하나를 사용하므로 별도 FS 바인딩 생략 불가. |
| `atlas.Image.Deallocate` 세트 미제거 오염 (L2) | **오진** | `putImagesOnSourceBackend`([atlas/image.go](../internal/atlas/image.go#L72-L86))에 `backend == nil` 가드와 프레임 종료 clear가 이미 존재. |

---

## 6. 권장 단계별 실행 로드맵 & 회귀 방지 체크리스트

### 실행 로드맵
- **Phase A (최우선 확정 버그 · 64 MiB 즉시 절감)**
  - Go 핵심: `atlas.DrawExternally` `bufferedWritePixelsArgs` flush, `commandQueueManager.flush` `asyncErr` 안전 처리 및 버퍼 정리 정책, Metal `CVDisplayLink` waiter-count/취소 가능 대기 수정, `theLevelsRegistry` ABA 수정(`img.mu → r.m` 또는 세대 번호), `disposeShaderCommand` nil 가드, OpenGL `context.reset()` `initErr` 보존.
  - 네이티브 즉효/안정성: Zig Vulkan `dummy_ubo_buf` `dedicated_hint = true`(64 MiB 예약 절감), DX12 `Present()` 락 스냅샷 분리(데드락 방지), Zig Metal 리사이즈 시 기존 drawable 폐기 & `abortBatch()` `surf.cleared` 복원, Zig Vulkan `ensureSwapchain` 사전 reserve·원자적 교체 & `memory.zig:308` 사전 용량 예약.
- **Phase B (확정 고영향 메모리 · 성능)**
  - `atlas.Image.allocate` `AllocNoExtend` 1차 패스, `zigdriver` `sharedUploadArena` 프레임 경계 재획득 및 실패 배치 생성 ID 무효화, DX12 `SwapChain.resize()` 실패 안전 롤백, 3D 정점 초기 스크래치 복사 제거, Vulkan `writePixels` 비겹침 배치 복사, `Image.Deallocate` 소유권 기반 대기 패스 취소.
- **Phase C (장기 메모리 회수 · 구조 개선 · 측정 후 미세 최적화)**
  - `host.Trim()` 미연결 캐시 확장(`pixelCache`, `vector` 스크래치, command object pool, Zig 빈 블록/`ReadbackBuffer`), Vulkan per-shader 파이프라인 캐시, Metal `MTLRenderPassDescriptor` 캐싱, DX12 Root CBV 전환, 벤치마크 검증 후 `beginBatch` 펜스 이동·`prependPreservedUniforms` 7-bit 마스크·`drawQuads` SIMD 검토.

### 수정 시 회귀 방지 체크리스트
- **`theLevelsRegistry` 락 순서**: 반드시 `img.mu → r.m` 순서 유지(`r.m → img.mu` 금지).
- **`prependPreservedUniforms` 7-bit 마스크**: `uint32sBuffer.alloc`은 0 초기화를 하지 않으므로 미사용 필드를 명시적으로 0 채움(또는 비교 범위 제한)해야 `sameInternal`/버전 캐시가 깨지지 않음.
- **펜스 대기의 `beginBatch` 이동**: `.intermediate` 배치 중복 대기 방지(프레임당 1회) 및 배치 사이 네이티브 호출(`acquireUploadArena` → `retireSharedChunk`)의 미초기화 슬롯 접근 주의.
- **Vulkan `writePixels` 복사 통합**: 겹치는 대상 영역은 Vulkan 스펙 위반이므로 겹침 검사 및 소스 `VkBuffer` 경계 보존 필수.
- **OpenGL `glFinish()`**: 드라이버 버그 워크어라운드(#211, #593, #3487)이므로 일괄 제거 금지.
- **Go DX12 Root CBV**: Go 3D 셰이더는 vertex stage에서도 `b1`을 읽으므로 Zig의 pixel-only `b1` 설정 복제 금지.
- **`Image.Deallocate` 대기 패스 취소**: 단순 `clearPending()` 치환 금지 — `theFillPathM` 하에서 원본/subimage 소유권 확인 및 `fillPathsState` 풀 반환 유지.
