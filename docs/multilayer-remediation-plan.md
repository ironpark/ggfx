# `ggfx` 다층 리뷰 근본 해결 및 아키텍처 개편 계획서 (Rev 2)

> **상태**: **전 단계 구현·검증 및 `v0.6.0` 릴리즈 완료** (Wave 0 ~ Wave 3, `BC-1` ~ `BC-4` C ABI v3 반영)
> **대상 보고서**: [docs/multilayer-review.md](multilayer-review.md) (기준 커밋 `d595640fc`)
> **교차 검증 이력**: 초안 작성 후 독립 아키텍처 리뷰어 **Fable**(`claude:fable`) 및 **Astra**(`codex:reviewer`)의 적대적(adversarial) 코드·스펙 대조 리뷰를 거쳐 Critical/Major 설계 허점 전수를 보완·확정한 개정판(Rev 2).
> **문서 목적**: 정적 리뷰에서 식별된 버그·동시성 결함·메모리 낭비·성능 병목을 개별 임시 패치(방어적 `nil` 체크, 전역 플래그 땜질, 우회 스텁)로 덮지 않고, **구조적 근본 원인 제거·과감한 호환성 파괴 변경(Breaking Changes)·Go 1.27 / Zig 0.17.1 관용적 패턴·기술 부채 청산·실질적 퍼즈/결함 주입 검증**의 5대 원칙에 따라 일괄 재설계한다.

---

## 0. 설계 헌장 (Engineering Charter) 및 오류 복구 분류 체계

[FORK.md](../FORK.md)에 명시된 바와 같이 `ggfx`는 더 이상 상위 Ebitengine과의 코드·API 호환성을 추종하지 않는 독립 렌더러(`ggui` / `ggwd` 전용 스택)다. 따라서 레거시 시그니처나 초기 C ABI v2 설계의 한계 때문에 어색한 우회 코드를 추가하는 것은 금지하며, 다음 5대 원칙을 모든 수정의 판정 기준으로 삼는다.

1. **근본 원인 우선 해결 (Prioritize Root-Cause Fixes)**: 증상 지점에 방어적 조건문을 흩뿌리는 대신, 잘못된 상태가 표현 가능했던 데이터 구조·락 계층·추상화 경계 자체를 재설계한다(단, 256B 더미 버퍼의 `dedicated_hint = true`처럼 원인 자체가 단일 파라미터 오지정인 완결 수정은 즉시 채택).
2. **우수한 해법을 위한 과감한 호환성 파괴 수용 (Embrace Breaking Changes)**: 하위 호환성을 지키느라 이중 상태나 런타임 금지 플래그를 유지하지 않는다. 공개 API(`ggfx`, `host`, `remote`), 드라이버 계약(`internal/graphicsdriver`), 네이티브 C ABI(`zig/include/ggfx_driver.h` → **ABI v3**) 및 형제 저장소(`ggwd`, `ggui`) 호출부를 함께 개편한다.
3. **언어별 관용적 패턴 준수 (Follow Idiomatic Patterns)**: Go 1.27(`weak.Pointer`, 제네릭 타입 안전 API, `errors.Join`, 무락 채널 시그널링)과 실제 설치된 Zig 0.17.1 표준 라이브러리 규약(`ensureTotalCapacity` 선예약 후 `*AssumeCapacity` 무실패 변이, 접근 가드를 강제하는 비공개 슬롯 헬퍼 `readySlot()`, 명시적 상태 enum/tagged union)을 준수한다.
4. **기술 부채 최우선 청산 (Prioritize Technical Debt Reduction)**: 임시 래퍼 `moveTo`, 레거시 `reflect` 유니폼 패킹, 파편화된 수명주기 상태, 반쪽짜리 3D 드라이버 계약, 호출자 없이 방치된 `host.Trim()` 단절 구간을 최우선으로 정리한다. 단, 워크로드 병목 근거 없이 동시성 복잡도만 높이는 투기적 최적화(`theFillPathM` 세분화 등)는 배제한다.
5. **실질 동작 및 퍼즈 테스트 집중 (Focus on Meaningful & Fuzz Testing)**: 단순 커버리지 채우기식 테스트나 잘못된 결과를 통과시키는 약한 불변식(`!Empty()`)을 배제하고, CPU 참조 오라클과의 픽셀 차분 퍼징·결정론적 OOM/API 실패 주입(`std.testing.checkAllAllocationFailures` + WSI 실패 shim)·동기화 배리어 기반 경합 재현으로 소유권 경계를 검증한다.

### 0.1 선결 아키텍처 계약: 오류 복구 가능성 2계층 분류 (Failure Taxonomy)

커맨드 큐 프록시 상태 전이, 배치 롤백, 다중 창 `Present` 정합성이 모순 없이 동작하도록 드라이버 오류를 아래 두 범주로 엄격히 고정한다([multilayer-review.md](multilayer-review.md) §4.1 해결).

| 분류 | 해당 오류 | 상태 전이 및 복구 규칙 |
|---|---|---|
| **치명적 장치 손실 (Terminal)** | GPU 물리적 제거(`GGFX_ERR_DEVICE_LOST` / `DXGI_ERROR_DEVICE_REMOVED`), 제출 이후 GPU 펜스/idle 대기 실패, 부분 제출 여부가 불확실한 커밋 오류, 렌더 스레드 종료(`ErrThreadStopped`) | 디바이스를 원자적 종료 상태(`deviceLost`)로 영구 래치. 이후 모든 작업은 부작용 없이 즉시 `ErrDeviceLost` 반환. 오직 `Terminate()` / `Close()`만 허용. |
| **복구 가능 거부 (Recoverable)** | 스왑체인/표면 손실(`GGFX_ERR_SURFACE_LOST`, 반복 `OUT_OF_DATE`), 단일 리소스 생성 OOM(`GGFX_ERR_OUT_OF_MEMORY`), 셰이더 컴파일 실패, 사전 검증(`preflight`) 거절 | **원자적 미생성 불변식("실패한 배치는 영구 핸들을 생성하지 않는다")**: 미커밋 GPU 명령·레이아웃·생성 핸들을 전량 롤백. 생성이 거부된 프록시는 `failed` 전이 후 해당 프록시 접근에만 명시적 에러 반환(스크린 이미지는 다음 프레임 `Screen()`에서 새 프록시로 교체 복구). 이미 큐에 있던 **미실행 `dispose*` 명령은 유실 없이 보존·재큐잉**하여 살아 있는 디바이스의 리소스 누수를 차단. |

### 0.2 증상 땜질(지양) vs. 근본 아키텍처 해법(채택) 대조표

| 리뷰 이슈 | 지양할 임시/결함 패치 | 채택할 근본 원인·파괴적 개편 해법 (교차 검증 확정) |
|---|---|---|
| `atlas.DrawExternally` 과거 픽셀 덮어쓰기 | 호출부마다 수동 flush 추가 | `DriverImage()` 노출 폐기, `RunExternal(driver, dst, f)`가 `dst != nil`일 때 쓰기 플러시·검증을 캡슐화하고 배치를 마지막 명령으로 종료 |
| `commandQueueManager.flush` `asyncErr` 조기 반환 | 단순 선검사(TOCTOU 잔존) 또는 `c.current = nil` 폐기 | `flush()`는 **모든 경로에서 `c.current`를 무조건 분리(detach) + `generation++` 전진**. 차용 명령(`ReadPixels`/`RunExternal`)은 분리된 prefix 정산 뒤에 순서 결합하고, 미실행 `dispose*`는 렌더 스레드 정리 큐로 승계 |
| `zigdriver` 실패 배치의 `OpNewImage` 핸들 불일치 | 무부작용 보장 없는 동기 `create_screen_image` 승격(드로우 순서 역전 유발) | 스트림 순서(`OP_NEW_*`)를 유지하되 **2단계 트랜잭션 리플레이어(Pass 1 무변이 전수 검증 + Pass 2 `HandleUndo` 롤백)** 및 Go 측 배치별 미확정 생성 ID 무효화 적용 |
| `CVDisplayLink` 경합 및 단일 뮤텍스 교착 | 타이머 리셋 미세 조정 또는 콜백과 `CVDisplayLinkStop`의 뮤텍스 공유(데드락 유발) | **무락(lock-free) 콜백(`tick chan struct{}` 용량 1 non-blocking send)** + 콜백이 절대 잡지 않는 수명주기 뮤텍스(`Start`/`Stop` 직렬화) + `select { tick / timer / closed }` 대기 |
| Vulkan `ensureSwapchain` 부분 실패 | 실패 시 기존 `oldSwapchain` 유지 시도(Vulkan 스펙상 이미 retired되어 영구 실패) | `vkCreateSwapchainKHR` 진입 즉시 `old_sc`를 활성 상태에서 분리, 선예약 로컬 스테이징 실패 시 `new_sc`·스테이징·`old_sc` 전량 파괴 후 명시적 `swapchain = null, needs_recreate = true` 전이 |
| Vulkan `memory.zig` 정렬 분할·반환 OOM | `free()` 내 인접 병합만 선행(비인접 중간 블록 반환 시 여전히 `insert` OOM 발생) | `n`개 활성 할당의 최대 자유 구간 수(`n + 1`) 불변식을 이용해 **`alloc()`에서 `live_allocs + 2` 용량을 선예약**, `free()` 전 경로를 무할당 `insertAssumeCapacity`로 무실패화 |
| `DrawTrianglesShaderOptions` 이중 유니폼 | `AppendUniforms`에 `reflect` 타입 스위치 패스트패스 추가 | **BC-1**: `map[string]any` 제거 및 `*ggfx.Uniforms` 단일화 (`internal/shader`에서 `reflect` 완전 삭제) |
| `remote.Replayer` 이중 은퇴 카운터 | `ManualRetire bool` 플래그로 런타임 메서드 호출 금지 | **BC-2**: 프로덕션 호출자가 0개인 공개 `(*Replayer).Retire()` 메서드 완전 삭제 |

---

## 1. 과감한 호환성 파괴 변경 명세 (Breaking Changes)

### BC-1. `ggfx` 공개 셰이더 유니폼 API 단일화 (`map[string]any` 제거)
- **대상 ([image_draw.go](../image_draw.go#L446-L456), [uniforms.go](../uniforms.go#L38-L85), [shader/uniforms.go](../internal/shader/uniforms.go#L28-L58))**:
  1. `DrawTrianglesShaderOptions`와 `DrawRectShaderOptions`에서 `Uniforms map[string]any` + `UniformBlock *Uniforms` + `checkUniformBlock`을 **`Uniforms *Uniforms` 단일 필드**로 통합한다.
  2. 기존 제네릭 `Set[T]` / `SetSlice[T]` / `SetBool` / `Reset` API를 그대로 유지한다(중복 비제네릭 `SetVec*` 추가는 벤치마크상 슬라이스 이스케이프가 확인될 때만 도입).
  3. `opts.Uniforms == nil`일 때 사용자 유니폼 블록을 선언한 셰이더에 대해서는 리플렉션 크기만큼 제로 채움(`0`) 스냅샷을 전달하고, `opts.Uniforms != nil`이면 대상 `Shader` 일치 검증 및 커맨드 큐 복사 스냅샷(호출 직후 호출자 재사용 안전) 계약을 보존한다.
  4. `shader.Program.AppendUniforms`, `internal/shader`의 `reflect` 의존성, `drawScratch.uniforms`를 삭제한다.
  - **형제 저장소 영향**: `ggwd` 변경 0건, `ggui` 5곳(`internal/render/{sdf,gradient,blur}.go`의 `UniformBlock:` → `Uniforms:` 필드명 치환), `ggfx` 내부 테스트 9곳 및 [shaders.md](shaders.md)·[FORK.md](../FORK.md) 동시 갱신.

### BC-2. `host` 및 `remote` 수명주기·화면·색공간·은퇴 계약 확정
1. **`host.Frame.Screen(s *Surface, width, height int) (*ggfx.Image, bool)` 확정 ([host/host.go](../host/host.go#L204-L218))**:
   - `width == 0 || height == 0`은 정상적인 창 최소화/축소 상태로 간주하여 **`(nil, false)`를 반환**한다. 이 경우 기존 `s.screen`을 폐기하지 않고 유지하되 `frameScreens` 등록·화면 clear·프레젠트를 건너뛰며, 복원 첫 프레임에서 `Kept = false` 및 전체 손상(full damage)이 적용되도록 표시한다.
   - `width < 0 || height < 0`, `s == nil`, 이미 폐기된 `Surface`, 유효하지 않은 `Frame` 토큰은 프로그래밍 계약 위반이므로 즉시 **패닉**한다.
   - **형제 저장소 영향**: `ggwd` 2곳(`internal/ui/event.go:526`, `ui_remote.go:372`) 및 [remote/nogpu_test.go](../remote/nogpu_test.go#L31) 동시 갱신.
2. **`host.Terminate() error` 전환 및 멱등성·컨텍스트 친화성 보장 ([host/host.go](../host/host.go#L132-L137), [render/render.go](../internal/render/render.go#L143-L158))**:
   - `Init` 이전 호출 또는 중복 `Terminate()` 호출은 패닉이나 에러 없이 `nil`을 반환한다(`ggwd`의 `defer Terminate()` + 명시적 종료 호출 패턴 완벽 호환).
   - 종료 순서는 반드시 **`PhaseTerminating` 진입(신규 GPU 프레임/읽기 차단) → 대기 중인 커맨드·지연 폐기 드레인 → 살아 있는 렌더 스레드(유효한 OpenGL 컨텍스트 위)에서 `driver.Close()` 실행 → `OSThread` 정지 → `PhaseTerminated` 확정 및 `atlas` 지연 큐를 즉시 폐기(auto-discard) 모드로 전환**한다. 이로써 `Terminate()` 이후 발생하는 `ggui`의 앱 종료 `Deallocate()`나 비동기 GC cleanup이 `atlas.deferred`에 무한 누적되지 않는다.
3. **`ColorSpaceDefault` 전 플랫폼 `ColorSpaceSRGB` 통일 ([host/host.go](../host/host.go#L119-L130))**:
   - macOS 전용 레거시 `DisplayP3` 자동 분기(`TODO #3349`)를 제거하고 전 플랫폼 기본값을 `ColorSpaceSRGB`로 일치시킨다(`ggui` CSS 테마 엔진의 sRGB 색상 전제 및 `remote` 기본 색공간과 정합).
4. **공개 `(*remote.Replayer).Retire()` 삭제 ([remote/remote.go](../remote/remote.go#L286-L289)) 및 `Surface` 동기 폐기 일원화 ([host/surface.go](../host/surface.go#L179-L202))**:
   - 프로덕션 호출자가 전무한 수동 `Retire()` 메서드를 공개 API에서 삭제하고 `render.CompletedFrames()` 단일 에포크 시계로 일원화한다(오프스크린 단위 테스트는 내부 패키지 테스트 헬퍼 또는 프레임 플러시 훅으로 검증).
   - 네이티브 창(`wl_surface`·`HWND`·`NSView`) 파괴 직전 또는 동일 핸들 재바인딩 시 큐잉된 비동기 `Dispose()`와 동기 `NewSurface` 간 역전이 발생하지 않도록 호스트 창 파괴 경로의 표준 계약을 `Surface.DisposeSync() error`(내부 `ClearPending` → `DiscardPending` 교체 포함)로 일원화한다.

### BC-3. `internal/graphicsdriver` 핵심 수명주기·역량 인터페이스 승격
- **변경 명세 ([graphicsdriver/graphics.go](../internal/graphicsdriver/graphics.go#L73-L119))**:
  1. `graphicsdriver.Graphics` 필수 인터페이스에 다음 세 메서드를 통합한다(드라이버 구현과 동일 Wave에서 일괄 전환하여 빈 스텁 방치 금지; 테스트용 임베디드 mock 드라이버 기반 타입 동시 제공):
     - `Close() error`: **렌더 스레드의 마지막 명령**으로 호출됨(`SingleThread` 모드는 호출자 스레드). OpenGL은 현재 컨텍스트에서 GL 리소스 정리, Metal은 autorelease pool 내 CB 완료 대기, DirectX는 GPU 큐 대기 후 `graphicsInfra.release()`(기존 `AddCleanup` 이중 해제 방지), `zigdriver`는 `ggfx_device_destroy` 호출.
     - `Trim() error`: 렌더 스레드에서 대기 명령 제출 및 GPU 유휴 확인 후 드라이버 내부 고수위 캐시 축소(device-lost 등 오류를 `host.Trim() error`까지 전파).
     - `Capabilities() DriverCapabilities`: `Initialize()` 이후 렌더 스레드에서 1회 조회되어 불변으로 캐시되는 역량 구조체(`MaxImageSize`, `FlipsY`, `ClipSpaceDepthZeroToOne`, `NeedsClearingScreen`, `SupportsA8`, `Supports3D`; 단 `Surface.FlipsY()`는 표면별 속성 유지, `remote` 드라이버는 `Supports3D: false` 명시).
  2. `OSThread.Call(f func()) error` 및 `CallAsync`는 스레드 정지 시 `ErrThreadStopped`를 반환하고, `runOnRenderThread(...) error`([graphicscommand/thread.go](../internal/graphicscommand/thread.go#L35))까지 에러를 전파해 스레드 종료 후 제로값을 성공으로 오인하는 버그를 차단한다.

### BC-4. `zig/include/ggfx_driver.h` → **C ABI v3** 개편 명세
`GGFX_DRIVER_ABI_VERSION`을 `3u`로 갱신하되, 과잉 설계나 순서 역전을 부르는 요소를 배제하고 아래 6개 계약을 정확히 고정한다.

1. **라이브러리 로더의 `ggfx_abi_version` 최우선 검증 ([zigdriver/library.go](../internal/graphicsdriver/zigdriver/library.go#L401), [library_unix.go](../internal/graphicsdriver/zigdriver/library_unix.go#L34))**:
   - 전체 심볼 테이블을 `dlsym`하기 **전에** `ggfx_abi_version` 단 하나만 먼저 조회해 `ver != GGFX_DRIVER_ABI_VERSION`이면 즉시 `ErrABIMismatch`를 반환한다(구버전 라이브러리가 `missing symbol` → `ErrBackendUnavailable`로 오분류되는 결함 해결).
2. **스트림 순서 보존 2단계 트랜잭션 리플레이어 & 핸들 정합성**:
   - `OP_NEW_IMAGE`와 `OP_NEW_SCREEN_IMAGE`는 드로우/폐기 명령과의 **절대적 FIFO 순서 보존** 및 **프레임당 1회 FFI 제출 유지**를 위해 배치 스트림 내에 그대로 유지한다(동기 `create_screen_image` 승격 시 미제출 `DRAW(old)`·`DISPOSE(old)`보다 리사이즈가 먼저 실행되는 순서 역전 방지).
   - **Pass 1 (무변이 전수 사전 검증)**: `beginBatch` 호출 전에 `cmds[]` 전체의 레코드 정렬·크기·`cmd_count`·payload/정점/픽셀 범위(오버플로 검사 산술) 및 핸들 상태 전이를 시뮬레이션 검증한다. 실패 시 백엔드 변이 `0` 상태로 즉시 거부한다.
   - **Pass 2 (`HandleUndo` 롤백 + Go 미확정 생성 무효화)**: 실행 중 복구 가능 오류(`OutOfMemory`, `SurfaceLost` 등) 발생 시 `abortBatch()`가 미커밋 CB·레이아웃과 함께 **해당 배치에서 생성된 이미지 핸들을 `HandleUndo` 로그로 전량 롤백**한다. Go `zigdriver` 역시 해당 슬롯에서 인코딩했던 미확정 생성 핸들을 즉시 무효화하고 `pendingDisposals`만 다음 배치 선두에 멱등 재큐잉한다.
   - `ggfx_read_pixels`의 `pending_batch` 인자는 폐기(또는 `prefix_committed` 출력 플래그 분리)하여 Go가 앞선 배치를 먼저 `ggfx_submit(Intermediate)`으로 확정 제출한 뒤 순수 `ggfx_read_pixels`를 호출하도록 분리한다.
3. **교차 스레드 안전 표면 슬롯 재사용 및 64비트 표면 토큰**:
   - `Image`·`Shader`는 렌더 스레드 단일 소유이므로 기존 밀집 `u32` 슬롯과 커밋 후 재사용을 유지한다(12비트 세대의 60fps LIFO 1분 래핑 문제 회피).
   - 메인 스레드와 렌더 스레드가 공유하는 `Surface`는 `OP_DISPOSE_SURFACE` 커밋 완료 후 슬롯 인덱스를 교차 스레드 자유 큐로 반환해 재사용하되, 외부 API(`ggfx_surface_create` 반환값, `set_window_state`, `kept`)에는 `32-bit slot | 32-bit generation`(`uint64_t`) 또는 슬롯별 32비트 세대 검증을 적용하고 Zig `HandleTable`에 활성 슬롯 밀집 리스트(`active_indices`)를 두어 하우스키핑 순회를 `O(활성 표면 수)`로 만든다.
4. **태그된 단일 주소 공간 정점/인덱스 전송 (`HOST_PTR` | `SHARED_ARENA`)**:
   - 공유 아레나 미지원(`null` 백엔드)이나 256 MiB 초과 폴백 시 불필요한 이중 복사(Go 슬라이스 → Go 힙 payload → GPU 버퍼)가 발생하지 않도록 `GgfxCmdSetVertices`가 두 모드를 명시적 플래그로 지원한다:
     - `GGFX_VERTICES_SHARED_ARENA`: 정점+인덱스 합산 크기가 공유 아레나 여유 공간 내에 들어갈 때(사전 합산 검증 후 부족하면 빈 배치 경계에서만 회전/폴백) Go가 공유 매핑 버퍼에 직접 1회 기록하고 `{arena_id, v_offset, v_bytes, i_offset, i_bytes}`(16B 및 백엔드 보고 정렬 준수)를 전달한다(`runtime.Pinner` 불필요). Vulkan `createSharedChunk`([vulkan/upload.zig](../zig/src/vulkan/upload.zig#L246))에 `vertex_buffer_bit | index_buffer_bit`를 추가한다.
     - `GGFX_VERTICES_HOST_PTR`: 폴백 및 `null` 백엔드에서는 기존 고정 슬라이스 포인터를 전달해 네이티브 업로드 링으로 **단 1회 복사**만 수행한다.
5. **완전한 3D · Depth · Cull ABI 및 `max_upload_arena_bytes`**:
   - `GgfxDriverCaps`: `GGFX_CAP_SUPPORTS_3D`, `uint64_t max_upload_arena_bytes`, `uint32_t vertex_alignment` 추가.
   - `GgfxShaderDesc.flags`: `GGFX_SHADER_IS_3D`, `GGFX_SHADER_VERTEX_READS_USER` 추가.
   - `GgfxCmdNewImage`: `GGFX_IMAGE_FLAG_DEPTH` 추가; 신규 `GGFX_OP_CLEAR_DEPTH`(`image_id`, `depth`, `rect`); `GgfxCmdDrawTriangles`에 `GgfxRenderState`(`depth_func`, `depth_write`, `cull_mode`) 편입.
6. **스레딩 계약 헤더 명문화 및 `ggfx_device_trim`**:
   - [ggfx_driver.h](../zig/include/ggfx_driver.h) 상단에 각 함수의 호출 스레드 규약(`create/destroy/surface_create/set_window_state/kept` vs 렌더 스레드 전용 `submit/create_shader/read_pixels/finish_forced_frame/trim`)을 명시하고, 렌더 스레드 전용 `GgfxStatus ggfx_device_trim(GgfxDevice* dev, char* err, size_t cap)`를 추가한다.

---

## 2. 계층별 근본 원인 해결 및 관용적 재설계

### 2.1 Layer 1: `host` · `internal/render` · `remote` · 루트 `ggfx`

#### (1) 직교 분리된 렌더러 수명주기 상태 모델 ([render/render.go](../internal/render/render.go), [host/host.go](../host/host.go))
- **근본 원인 및 실제 제약 반영**:
  - `Init` 이전에도 패키지 `init()`(`whiteImage`)과 헤드리스 테스트들이 이미지를 만들고 그리며(`deferred`), WebGL은 `Init` 성공 후 첫 `NewSurface`까지 `driver == nil`이고, 데스크톱 OpenGL은 `SetGLContext` 이후에야 `atlas.Initialize`가 가능하다. 또한 모든 진입점에 단일 RW 락을 씌우면 `DrawExternally`(`dst.mu` 선획득)와 `readPixels`(`lifecycleM.RLock → img.mu`)가 `Terminate` 쓰기 락과 교착한다.
- **재설계**:
  - 수명주기를 3개 직교 축으로 분리한다:
    1. **프로세스 수명 단계 (`phase`: `Uninitialized → Running → Terminating → Terminated`)**: 원자적 CAS로 전이. `Uninitialized`에서는 CPU/지연(`deferred`) 이미지 연산을 100% 허용하되 프레임/동기 픽셀 읽기는 명시적 에러 반환. `Terminated`에서는 `atlas` 지연 큐가 자동 폐기 모드로 동작.
    2. **디바이스 준비 상태 (`deviceReady`)**: 드라이버 및 GL 컨텍스트 바인딩 완료 여부 추적.
    3. **프레임 단계 (`inFrame` + `frameID`)**: 호스트 루프 단일 고루틴 소유 계약으로 문서화하고 토큰 검증 수행.
  - **엄격한 락 계층 불변식**: `lifecycleM`(최외곽, 교차 고루틴 `ReadPixels`·`Trim`·`DrainDisposals` 대 `Terminate` 직렬화 전용; 콜백·메인스레드 디스패치 대기 금지) → `img.mu`(`id` 오름차순) → `atlas.backendsM` → `registry.mu`(최말단 leaf 락). `DrawExternally`는 반드시 `dst.mu` 바깥에서 수명 단계를 검증한다.

#### (2) 제네릭 `weakRegistry[T]` 도입 및 `pixelCache` 등록·임계값 개편 ([render/image.go](../internal/render/image.go#L89-L160), [render/pixelcache.go](../internal/render/pixelcache.go#L30-L373))
- **`weakRegistry[T]` (`entity.mu → registry.mu`)**:
  - Sweep 호출 시 레지스트리 락 아래에서 로컬 슬라이스로 약한 포인터 목록을 복사(동시 sweep 간 `r.tmp` 공유 레이스 제거)한 뒤 락을 풀고 각 엔티티의 `entity.mu`를 개별 획득한다(`imagesLocker`와 순환 없음).
  - 더 이상 유지할 캐시가 없으면 **`entity.mu`를 보유한 상태에서 leaf 락 `registry.mu`를 획득**해 플래그 해제와 맵 삭제를 원자적으로 수행하여 ABA 재등록 유실을 원천 제거한다.
- **`pixelCache` 클린 타일 등록 및 1 MiB 단일 타일 임계값**:
  - `writeBackPixelsIfNeeded`를 통한 `dirty → clean` 전이뿐 아니라 **순수 `At`/`ReadPixels`(`ensureTile`)로 클린 타일이 최초 생성될 때**도 즉시 `thePixelCacheRegistry`에 등록해 유휴 sweep 및 `host.Trim()`이 회수하게 한다(부분 덮어쓰기·`dots` 합성·`PixelFormatA8` bpp 보존).
  - 단일 타일 임계값(`maxPixelsCacheSize`)을 기존 `16 MiB`(`2048²`)에서 **`1 MiB`(`512²`)**로 낮춰 대형 이미지 1픽셀 조회 시 16 MiB 할당 폭증을 막으면서도 소형 이미지 순차 `At()` 스캔의 1회 리드백 효율은 유지한다.

#### (3) Mipmap 서브이미지 `2^L` 격자 정렬 불변식 ([render/mipmap.go](../internal/render/mipmap.go#L123-L181))
- **근본 원인 (교차 검증으로 수식 교정)**:
  - 기존 mip 체인은 바닥 나눗셈(`w / 2`)으로 생성되므로 홀수 끝 텍셀(예: `w=5`의 `x=4`)은 상위 레벨에 아예 존재하지 않으며, 단순 `floor(min)`/`ceil(max)` 클램프는 서브이미지 바깥 이웃 픽셀을 안으로 번지게(bleeding) 만든다.
- **재설계**:
  - 기존 `floor(w / 2)` 체인을 유지하되, 서브이미지 사각형 `r`에 대해 **유효 소스 경계가 `2^L` 격자에 정확히 정렬(`r.Min.X & ((1<<L)-1) == 0` 등)되고 `r.Max`가 실제 생성된 레벨 커버리지(`(sizeForLevel(parentW, L) << L, sizeForLevel(parentH, L) << L)`) 이내에 완전히 포함되는 최대 레벨 `L`**까지만 선택한다(홀수 끝 걸침·비정렬 서브이미지는 `L = 0` 사용; 미사용 소스 슬롯의 빈 `Rect{}` 센티넬은 그대로 보존).

#### (4) `DiscardPending` · 3D 무복사 · `DrawImages` 원자적 사전 검증
- **`DiscardPending` ([image.go](../image.go#L175), [vector/fill.go](../vector/fill.go#L122-L136))**: `bridge.Pending[I]`에 `DiscardPending(I)`를 추가하고 원본 이미지 전용(`Deallocate`는 서브이미지에서 no-op)으로 `theFillPathM` 아래에서 `imageHooks.Pending(dst) == f` 확인 후 슬롯 해제·`f.reset()`·풀 반납을 수행한다(`Image.Deallocate()`와 `host` 화면 교체에 공통 적용).
- **3D 정점 초기 스크래치 복사 제거 ([image_draw.go](../image_draw.go#L559-L578))**: `shader.Is3D()`일 때 초기 스크래치 복사를 생략하고 `vertexFloats(vertices)`를 전달한다(프레임 밖 `atlas` 복제 및 `commandQueue` 복사는 유지).
- **입력 검증 일원화 ([drawimages.go](../drawimages.go#L74-L103))**: `DrawImages` 진입 초입에서 슬라이스 전 원소의 `nil`/폐기 여부를 일괄 사전 검증해 mipmap 폴백 분기 도중 앞 원소만 그려진 채 패닉하는 부분 변이를 막고, `DrawImage(nil)`, `Shader == nil`, 잘못된 enum에 명시적 진단 패닉을 부여한다. `At`/`RGBA64At`의 `copyCheck`·`updateAccessTime` 누락과 범위 밖 `Set`의 조기 `flushPending`을 수정한다.

---

### 2.2 Layer 2: `internal/graphicscommand` · `internal/atlas` · `internal/packing` · `internal/thread`

#### (1) 커맨드 큐 무조건 분리(`detach`) · 미실행 폐기 승계 · 프록시 상태 머신 ([commandqueue.go](../internal/graphicscommand/commandqueue.go), [command.go](../internal/graphicscommand/command.go))
1. **무조건 `detach` 및 순서 결합 동기 실행 (TOCTOU 제거)**:
   - `commandQueueManager.flush()`는 이전 `asyncErr` 유무와 관계없이 프로듀서 락(`backendsM`) 아래에서 **항상 `prev := c.current`를 분리하고 `c.generation++`를 전진**시킨다(`c.current`에 명령을 남긴 채 조기 반환하는 경로 완전 삭제).
   - `ReadPixels` 및 `RunExternal`은 앞선 `prev` 큐 뒤에 순서 결합된 별도 동기 요청으로 렌더 FIFO에 투입한다. 렌더 스레드에서 앞선 비동기 작업 또는 `prev`가 복구 가능 오류를 냈다면, 이미 소유한 생명주기 명령들은 정산하되 **호출자 버퍼/콜백을 참조하는 차용 실행 본체만 건너뛰고** `errors.Join(priorErr, flushErr)`를 반환한 뒤 대기 완료 후에만 호출자에게 복귀한다.
2. **실패 큐의 미실행 명령 정산 규약 (`resetCommands` 개편)**:
   - **(개정) 명령 단위 복구 가능 거부는 배치를 중단하지 않는다**: 한 명령의 복구 가능 오류는 그 명령과 그 명령에 의존하는 프록시에만 영향을 주고 배치는 다음 명령부터 계속 실행되며, 수집한 오류를 플러시 끝에 `errors.Join`으로 반환한다. 생성 실패는 해당 프록시만 `proxyFailed`로 전이하고, 살아 있지 않은 프록시를 쓰는 드로우/쓰기는 드라이버 호출 없이 건너뛴다. 아틀라스 복사·클리어·픽셀 쓰기가 효력을 잃으면(건너뜀, 드라이버 거절, `Begin` 실패, 배치 단위 롤백 드라이버의 `End` 실패) 대상 이미지를 무효화(`IsInvalidated`)해 빈 픽셀이 유효해 보이지 않게 한다. 아래 정산 규약은 배치 **전체**가 실패해 명령이 미실행으로 남는 경우(치명적 오류, `Begin`/`End` 실패)에만 적용된다.
   - 배치 전체가 실패해 미실행 명령이 남았을 때:
     - 미실행 `newImageCommand` / `newShaderCommand` → 대상 프록시를 `proxyFailed`로 전이.
     - 미실행 `disposeImage` / `disposeShader` / `disposeSurface` (대상이 `proxyLive`인 경우) → 버리지 않고 **렌더 스레드 보류 폐기 큐(pending disposals)**로 이관해 다음 플러시 또는 `Terminate`에서 반드시 실행(치명적 `deviceLost`일 때만 디바이스 전체 파괴에 위임).
     - 미실행 `writePixelsCommand` → 아직 `Take()`되지 않은 `ManagedBytes` 전량 `Release()`(`Image.Dispose` 시 `bufferedWritePixelsArgs`에도 동일 적용하여 풀 재사용 회수), 이미 `Take()`된 버퍼는 `uploadedBytes` 경로로만 단일 반납.
     - `callbackCommand` → 성공 실행과 중단(`aborted`)을 구분 전달하여 `Surface` 리사이즈 세대 게이트가 실패를 성공으로 오인하지 않게 한다.
3. **프록시 상태 머신 (`proxyUninit` / `proxyLive` / `proxyFailed` / `proxyDisposed`)**:
   - `dispose*Command.Exec`는 `proxyLive`일 때만 드라이버 `Dispose()`를 호출하고 나머지는 멱등 종료하며, 읽기/쓰기/드로우 명령은 `proxyLive`가 아닐 때 패닉 대신 명시적 에러를 반환한다.
4. **`OSThread.Call` 채널 풀 안전 규약 ([thread/thread.go](../internal/thread/thread.go#L108-L145))**:
   - 용량 1 `chan struct{}` 풀을 사용하되, 작업 큐 핸드오프가 성사된 이후에는 `t.stopped`와 경합 `select`하지 않고 **반드시 `<-done` 수신 완료 후에만 채널을 풀에 반납**한다(핸드오프 자체가 `t.stopped`로 거절된 경우에만 즉시 풀 반납하고 `ErrThreadStopped` 반환).

#### (2) `RunExternal` 캡슐화 (`DriverImage()` 삭제) ([graphicscommand/external.go](../internal/graphicscommand/external.go), [atlas/external.go](../internal/atlas/external.go))
- `(*graphicscommand.Image).DriverImage()`를 삭제하고 `RunExternal(driver, dst *Image, f func(graphicsdriver.Graphics, graphicsdriver.Image) error) error`로 변경한다.
- `dst != nil`이면 `dst.flushBufferedWritePixels()`를 먼저 큐잉하고 실행 시점에 `dst`가 `proxyLive`인지 검증한 뒤 드라이버 이미지를 넘기며(`dst == nil` 오프스크린 리플레이는 `(driver, nil)` 전달), 외부 콜백이 자체 `SetVertices`를 바인딩하므로 반드시 해당 `FlushModeIntermediate` 배치의 **마지막 명령**으로 실행된다. `render.DrawExternally`는 성공·실패 모두에서 `dst`의 `pixelCache`와 mipmap을 무효화한다.

#### (3) 아틀라스 2패스 할당 및 저수준 `enqueueBlitRegion` 통합 ([atlas/image.go](../internal/atlas/image.go), [atlas/compact.go](../internal/atlas/compact.go))
- **2패스 할당**: `(*Image).allocate`에서 적격 페이지(`b.page != nil && source/format 일치 && !forbidden`)에 대해 **Pass 1 `AllocNoExtend`**를 먼저 수행(성공 시 `addImage` 소유자/면적 단 1회 등록 및 cleanup 연결)하고, 전 페이지가 부족할 때만 **Pass 2 `tryAlloc`(확장)**을 수행한다.
- **저수준 Blit 발행 계층 통합 및 `moveTo` 제거**: 페이지 전체 확장(`tryAlloc`), 단건 격리/복귀(`ensureIsolatedFromSource`/`putOnSourceBackend`), 다건 선예약 일괄 이동(`compact`의 단일 드로우 병합)은 각자의 커밋·롤백 단위가 다르므로 억지로 하나의 노드 이동 함수로 묶지 않고, **패딩·포맷·해저드·커맨드 발행을 담당하는 저수준 `enqueueBlitRegions` 계층만 단일화**하면서 임시 `*atlas.Image`와 이중 `AddCleanup`을 만들던 `moveTo`를 제거한다.
- **무할당 페이지 통합 & 7-bit 내부 유니폼 마스킹**:
  - `consolidatePages`는 `[4][]*backend` 재사용 스크래치를 사용한다.
  - `prependPreservedUniforms`는 `clear(uniforms[:72])` 후 양 스테이지(VS/FS)·동적 인덱싱·블록 전체 접근·2D/3D 투영 센티넬·Y-flip을 모두 반영한 보수적 7-bit 도달 마스크에 따라 필요한 구간만 기록한다(`ir == nil`이면 전 구간 기록; 기존 ` 전체 기록 + FilterInternalUniforms` 결과와의 바이트 완전 일치를 차분 테스트로 강제).

---

### 2.3 Layer 1 (`vector`): 와인딩 보존 초대형 AA 타일링 · 스텐실 예산 · 패스 순서

1. **와인딩 보존(Winding-Preserving) 초대형 AA 경로 타일링 ([vector/atlas.go](../vector/atlas.go#L118-L284), [vector/fill.go](../vector/fill.go#L390-L695))**:
   - `limit := ggfx.MaxImageSize()`; 드라이버 초기화 전(`limit == 0`)에는 보수적 상한 `4093`을 사용해 `0` 분할을 방지하고 `stencilCache.newPage` 및 반올림 backing 크기까지 양 축 모두 `limit` 이하로 제한한다.
   - **기하학적 불변식 (필수)**: 스텐실 채우기는 서브패스 시작점(`subpath.start`) 기준 방향성 팬(fan)과 2차 베지어 보정 삼각형의 가산 블렌딩으로 non-zero / even-odd 와인딩을 계산하므로, **경로 선분을 타일 사각형으로 잘라내거나 재닫기(re-close)하는 것은 엄격히 금지**한다(타일 전체를 감싸는 외곽 사각형 내부 타일의 와인딩이 `0`으로 깨짐).
   - 대신 `2 * rb.Dx() > limit || rb.Dy() > limit`인 초대형 경로는 정수 반개구간(half-open) 타일 목록으로 분할한 뒤, **원본 팬·곡선 삼각형 전체를 원래 앵커·방향·샘플 위상 그대로 타일 좌표계로 평행이동하여 두 AA 절반 각각에 하드웨어 scissor만 걸어 렌더링**한다(삼각형 단위 CPU 컬링은 샘플 오프셋 확장 AABB가 타일과 완전히 분리된 삼각형에 한해서만 보수적으로 허용). 타일 분할 경로는 `contained` 배칭 패스트패스를 사용하지 않고 일시(transient) 스텐실 타겟을 거쳐 **원본 경로 간 블렌드 순서대로** 타일별 커버 쿼드를 발행한다.
2. **`stencilCache` 고정 예산(`pinnedBytes`) 판정 정밀화 ([vector/stencilcache.go](../vector/stencilcache.go#L222-L313))**:
   - 기존 페이지 빈 공간 배치를 먼저 시도하고, 실패 시 현재 플러시에서 최초 참조/할당될 때만 반올림된 실제 페이지 바이트를 `pinnedBytes`에 가산한다.
   - **재사용 가능한 크기의 비고정 단일 victim 페이지가 하나도 없고 `pinnedBytes + newActualPageBytes > stencilCacheMaxBytes`**일 때만 비고정 페이지 축출을 건너뛰고 즉시 `nil`(일시 스텐실 폴백)을 반환한다.
3. **렌더 타겟 중심 루프 전환 & 수치 안정성 ([vector/fill.go](../vector/fill.go#L359-L427), [vector/util.go](../vector/util.go#L59-L270))**:
   - `fillPaths` 루프를 **`타겟 스텐실 이미지 → [직선(fillShader), 곡선(bezierShader)]`** 순으로 전환해 렌더 패스 전환을 절감한다(`theFillPathM` 세분화는 단일 UI 고루틴 구조상 실익 없이 풀링된 `fillPathsState` ABA 위험만 높이므로 보류).
   - 비-AA `StrokeLine`·`StrokeRect`·`FillRect`·`FillCircle`·`StrokeCircle`에 입력 및 산술 결과(`cx ± r`, `x + width` 오버플로 포함) 유한수(`isRegularF32`) 검증을 적용하고, 양수 반지름 `circleVertexCount` 하한을 `max(4, ...)`로 보장한다.

---

### 2.4 Layer 3: Go GPU 드라이버 (`metal` · `opengl` · `directx` · `zigdriver`)

#### (1) Go Metal: 무락 콜백 `displayPacer` · 렌더 스레드 창 상태 작업 · 패스 재사용
- **무락 콜백 기반 `displayPacer` ([displaylink_macos.go](../internal/graphicsdriver/metal/displaylink_macos.go), [view_macos.go](../internal/graphicsdriver/metal/view_macos.go))**:
  - `CVDisplayLinkStop`은 진행 중인 출력 콜백이 반환할 때까지 블로킹하므로 콜백과 `Stop`이 같은 뮤텍스를 잡으면 교착한다.
  - 따라서 출력 콜백은 **어떠한 뮤텍스도 잡지 않고 용량 1 `tick chan struct{}`에 non-blocking send(`select { case p.tick <- struct{}{}: default: }`)만 수행**한다.
  - 수명주기 뮤텍스 `p.mu`는 오직 `Start`/`Stop`/`Release`·`waiters`·`lastActive`·`timerEpoch`·`closed`만 직렬화한다. 대기자는 `cvDisplayLinkStart == kCVReturnSuccess` 확인 후 `select { case <-p.tick: case <-sleepTimer.C: case <-p.closed: }`로 대기하며(정상 상태에서는 VSync tick으로 깨어나고 디스플레이 절전 등 장시간 무응답 시에만 긴 안전 타이머 동작), `stopIdle`은 `p.mu` 아래에서 `waiters == 0 && time.Since(lastActive) >= linkIdle` 및 `timerEpoch` 일치를 확인한 뒤 정지한다.
- **`SetWindowState` 숨김 창 회수 보존 ([view_macos.go](../internal/graphicsdriver/metal/view_macos.go#L118-L163))**:
  - 창이 숨겨지면(`hidden = true`) 이후 프레임 `Begin()`이 더 이상 호출되지 않으므로 단순 플래그 기록만으로는 drawable이 회수되지 않는다. 원자적 세대/상태 기록과 함께 **순서 보장된 렌더 스레드 작업을 큐잉**하여 진행 중인 미표시 drawable이 없을 때 즉시 렌더 스레드에서 `dropDrawables` + `Kept`/전체 손상 초기화를 수행한다(`MainThreadRunner` 라이브 리사이즈 트랜잭션 동작 유지).
- **`reusableRenderPass` 전 첨부 초기화 & `mtl.Buffer` 캐싱 & 멱등 `Dispose`**:
  - 3곳의 패스 인코더 생성 경로 모두에서 color·depth·**stencil** 첨부와 load/store/clear 값을 매 패스 명시 기록하고, 인코더 생성 직후 디스크립터의 텍스처 참조를 `0`으로 비워 스테일 depth 상속과 텍스처 수명 연장을 원천 차단한다.
  - `mtl.Buffer`는 생성 시 `length`·`contents`를 캐시하고, `Shader.Dispose()`는 소유한 VS와 공유 VS를 구분 해제한 뒤 `s.rpss` 맵 참조를 비우고 `rceState`에 기록된 파이프라인 ID를 무효화한다.

#### (2) Go OpenGL / WebGL: 컨텍스트 귀속 초기화 & 보수적 해저드 관리
- **`Initialize()` 심볼 로드 분리 ([opengl/context.go](../internal/graphicsdriver/opengl/context.go#L186-L218))**: `makeContextCurrent` 이후 컨텍스트에 귀속된 `LoadFunctions()` 결과를 명시적 상태(`loaded`, `loadErr`)로 보존해 1회 실패 후 null 함수 포인터 호출을 차단하고, 컨텍스트 복원(`Reset`) 시 역량/상태 캐시를 재검증한다.
- **멱등 `Dispose()` 및 WebGL 버퍼 축소**: `Image.Dispose`/`Shader.Dispose` 시 GL 이름을 `0`으로 지우고, WebGL `tmpArrayBuffer`를 `defaultContext` 소유 + `Trim()` 축소로 전환한다. *(참고: OpenGL `WritePixels`의 `glFinish()`는 과거 드라이버 버그 워크어라운드 범위가 특정 텍스처에 국한된다는 실기 검증 전까지는 기본 전역 동작을 유지하고 선택적 실험 플래그로만 분리한다.)*

#### (3) Go DirectX 12: 아키텍처 호환 Root CBV & 다중 창 부분 실패 정합성
- **Root CBV 전환 ([pipeline12_windows.go](../internal/graphicsdriver/directx/pipeline12_windows.go), [api_64bit_windows.go](../internal/graphicsdriver/directx/api_64bit_windows.go), [api_32bit_windows.go](../internal/graphicsdriver/directx/api_32bit_windows.go))**:
  - 64비트/32비트 `_D3D12_ROOT_PARAMETER` 구조체에 Root Descriptor(`ShaderRegister`, `RegisterSpace`) 레이아웃과 `SetGraphicsRootConstantBufferView` vtbl 래퍼(386 64비트 GPU VA 상·하위 32비트 분할 전달 포함)를 구현한다.
  - Root Param 0(`b0`, `VISIBILITY_ALL`), Root Param 1(`b1`, `VISIBILITY_ALL`), Root Param 2(SRV 테이블 `t0..t3`, `VISIBILITY_PIXEL` — 바인딩 인덱스 `1 → 2` 갱신)로 구성한다.
  - 사용자 유니폼이 `0`바이트인 셰이더에도 현재와 동일하게 `userSize = max(..., 256)` 256B 정렬 제로 링 구간 VA를 바인딩해 null GPU VA 역참조 가능성을 원천 배제하며, 커맨드 리스트 `Reset`마다 `b0`/`b1`/SRV 바인딩 캐시를 무효화한다.
- **다중 창 `Present` 및 프레임 슬롯 전진 ([graphics_windows.go](../internal/graphicsdriver/directx/graphics_windows.go#L658-L682), [graphics12_windows.go](../internal/graphicsdriver/directx/graphics12_windows.go#L992-L1068))**:
  - 각 스왑체인 `Present()` 직후 성공한 창의 `drawn = false` 및 `backBufferIndex`를 즉시 갱신하고 나머지 창도 계속 진행한 뒤 에러를 합산한다.
  - 이미 `ExecuteCommandLists`가 제출된 프레임 슬롯은 일부 창 `Present`가 실패하더라도 **반드시 펜스 `Signal` 및 슬롯 전진 bookkeeping을 수행**해 미완료 커맨드 할당자 재사용을 막는다(`Signal` 자체 실패는 `deviceLost`).
  - DComp 스왑체인 축소는 프레임 밖 `Trim()`에서 직접 `ResizeBuffers`를 부르지 않고 **축소 요청 플래그만 기록**한 뒤 해당 창에 대한 다음 드로우 직전(창 크기 변경 시에도)에 안전하게 적용하며(다시 그리지 않는 창은 건드리지 않는다) `Kept = false`로 초기화한다.

---

### 2.5 Layer 4: Zig 네이티브 드라이버 (`zig/src/*`)

#### (1) `readySlot()` 컴파일 타임 가드 및 단조 제출 시리얼(`submission_serial`) 회수 ([vulkan/backend.zig](../zig/src/vulkan/backend.zig), [dx12/backend.zig](../zig/src/dx12/backend.zig))
- **근본 원인**: `ensureSlotReady(next)`만으로는 빈 프레임 뒤 회전된 공유 업로드 청크의 GPU 완료가 증명되지 않으며, dispose 전용 배치가 CB 오픈 없이 슬롯 지연 리스트에 접근하거나 `.intermediate` 배치가 이전 청크의 VB/IB 바인딩을 계속 참조할 수 있다.
- **재설계**:
  1. `frames` 배열 직접 접근(`currentFrame()`)을 제거하고 유일한 접근자 `fn readySlot(self: *Backend, diag: *Diag) Error!*FrameSlot`을 통해 슬롯 최초 접근 시 1회 펜스 대기·리소스 회수·프레임 업로드/VB/IB 캐시 리셋이 누락 없이 실행되게 강제한다(메인 스레드 export 함수들은 슬롯 비접근). 단, Vulkan `.end_frame`에서 표면이 그려진 경로([vulkan/backend.zig](../zig/src/vulkan/backend.zig#L906-L940))는 현 슬롯 대기 후 `discardAcquired`를 수행하는 기존 WSI 세마포어 수명 규약을 유지한다.
  2. 디바이스 전역 **단조 증가 `submission_serial: u64` (`last_submitted` / `last_completed`)**를 도입한다. `SharedChunkPool` 청크와 업로드 버퍼는 자신이 바인딩되어 실제 제출된 마지막 시리얼(`last_used_serial`, `.intermediate` 간 유지되는 활성 VB/IB·유니폼 바인딩 포함)을 기록하며, **현재 바인딩에서 해제되고 `last_completed >= last_used_serial`이 확인된 시점에만** 풀로 복귀한다.

#### (2) Vulkan `ensureSwapchain` 은퇴 스펙 준수 & 무실패 `MemoryAllocator.free()` ([vulkan/swapchain.zig](../zig/src/vulkan/swapchain.zig), [vulkan/memory.zig](../zig/src/vulkan/memory.zig))
- **`ensureSwapchain` (VUID-01285 준수)**:
  - `vkCreateSwapchainKHR`에 `oldSwapchain`을 넘기는 순간 성공·실패와 무관하게 `old_sc`는 retired 상태가 된다. 따라서 호출 직전 `waitIdleChecked` 후 `old_sc`를 활성 상태에서 분리하고, 로컬 선예약(`ensureTotalCapacity`) 스테이징 중 어느 단계라도 실패하면 `errdefer`가 **부분 생성 뷰/FB/세마포어 + `new_sc` + 구 뷰/세마포어 + `old_sc`를 단일 소유권으로 전량 파괴**한 뒤 `self.swapchain = .null_handle; self.needs_recreate = true; self.acquired_index = null;`로 전이한다(다음 재시도는 `oldSwapchain = .null_handle`로 안전 시작).
- **무실패 `MemoryAllocator` & 256B 더미 UBO 전용화**:
  - `descriptors.zig:362`의 `dummy_ubo_buf`에 `dedicated_hint = true`를 적용해 **64 MiB 블록 점유를 즉시 제거**한다.
  - `alloc()`에서 분할·커밋 전에 `try blk.free_regions.ensureTotalCapacity(self.gpa, blk.live_allocs + 2)`를 보장해 정렬 분할 OOM 유실과 `free()`의 중간 고립 구간 삽입 OOM을 모두 `0`으로 만든다(`blocks` 배열은 null tombstone으로 인덱스를 고정해 `Allocation.block_index` 불변 유지).
  - 완전히 빈 64 MiB 비전용 블록은 `(memory_type_index, linear, mapped != null)` 키별로 N 프레임 유휴 유예 후 반환(프레임 간 스래싱 방지)하고 `ggfx_device_trim` 시 전량 반환한다.
- **셰이더 소유 PSO 맵 & `writePixels` 비겹침 병합 (VUID-12483)**:
  - 공유 `VkPipelineCache`·공용 정점 모듈은 백엔드에 유지하되 PSO 해시맵만 각 `Shader`로 이전(3D 커스텀 정점 셰이더 모듈도 해당 `Shader`가 소유해 무한 캐싱 방지)하고 `Backend.deinit` 및 `drainDeferred`에서 누수 없이 파괴한다.
  - `writePixels`는 같은 소스 `VkBuffer` 내 서로소 대상 영역만 단일 `vkCmdCopyBufferToImage`로 묶고(VUID-12483 준수), 이전 복사 대상 사각형과 교차할 때만 플러시 + `TRANSFER_WRITE → TRANSFER_WRITE` 배리어를 삽입해 WAW 순서를 보존한다.

#### (3) Zig DX12 무락 `Present`/`ResizeBuffers` & Zig Metal CB 커밋 경계 상태 관리
- **Zig DX12 ([dx12/backend.zig](../zig/src/dx12/backend.zig), [dx12/swapchain.zig](../zig/src/dx12/swapchain.zig))**:
  - 힙 고정 `*Surface` 스냅샷 후 `surfaces_lock` 밖에서 `Present()`와 `ResizeBuffers()`를 호출한다.
  - 부분 창 `Present` 실패 시에도 이미 실행된 커맨드 리스트의 펜스 `Signal`·슬롯 전진을 반드시 수행하고, `SwapChain.resize()` 실패 시 부분 획득 백버퍼/RTV를 정리한 뒤 버퍼 무효 상태(`buffers_valid = false`, device-removed 시 `markDeviceLost`)로 전이하며 `currentResource()`의 `.?`를 `error.SurfaceLost`로 교체한다.
- **Zig Metal ([metal/backend.zig](../zig/src/metal/backend.zig), [metal/surface.zig](../zig/src/metal/surface.zig))**:
  - 3-상태 `DrawableState`(`fresh`, `from_last`, `incomplete`) 및 리사이즈/치수 불일치 시 미표시 drawable·`sc.drawing`·`last` 폐기를 도입한다.
  - 배치 중간에도 타겟 전환·`readPixels` 등으로 `cb.commit()`이 일어나므로, **`committed_cleared` 승격은 `endBatch`가 아닌 단일 `commitCommandBuffer` 헬퍼에서 수행**하고 `abortBatch()`는 미커밋 CB 이후 변경분과 해당 미커밋 CB에서 획득한 drawable만 정확히 롤백한다.
  - 2D 업로드 `sourceBytesPerImage = 0` 규약 준수, `viewport.znear = 0.0, .zfar = 1.0` 정정, 64-버킷 비트마스크 버퍼 풀을 적용한다.
- **Zig `sync.zig` & `errors.zig`**:
  - Zig 0.17.1에는 `io` 인자 없는 `std.Thread.Condition`이 없으므로 기존 정적 초기화(`= .{}`)를 깨지 않도록 macOS 전용 `extern "c" fn pthread_cond_timedwait_relative_np` 상대 시간 대기를 적용해 벽시계 역행 문제를 해결하고(Windows는 이미 상대 ms 대기), `Diag.set`/`print` 모두 `cap == 0/1` 안전성 및 UTF-8 코드포인트 경계 보존 단일 패스 기록을 수행한다.

---

## 3. End-to-End 메모리 회수 파이프라인 (`Trim`) 및 생태계 연동

`host.Trim()`이 죽은 API로 남지 않도록 **호출 주체(`ggwd` 유휴 루프)부터 네이티브 GPU 블록 회수까지** 전 구간 스레드·소유권 규약을 확립한다.

1. **`ggwd` 유휴 진입 시 자동 `host.Trim()` 호출**: 이벤트 구동 창 루프가 더 이상 그릴 프레임이 없어 유휴 대기로 전환할 때(일정 유휴 디바운스 경과 시) `host.Trim()`을 호출하도록 연결한다.
2. **엄격한 실행 순서 (`render.Trim() error`)**:
   - **Step 1 (CPU/지연 정산)**: 프레임 밖 검증 후 `theLevelsRegistry` 유휴 mipmap 및 `thePixelCacheRegistry` 클린 타일 회수, `vector` 스텐실 캐시 축출 및 전역 정점/인덱스 스크래치 축소, `atlas` 페이지 통합 및 신규 발생한 `dispose*` 명령 큐잉.
   - **Step 2 (렌더 스레드 제출 & 전 슬롯 GPU 대기)**: 대기 중인 커맨드 큐를 렌더 스레드에서 제출하고, `Graphics.Trim() error`가 렌더 스레드 위에서 **전 프레임 슬롯의 checked GPU 완료 대기(`waitIdleChecked`)**를 수행한 뒤 지연 파괴 리소스를 전량 수거한다.
   - **Step 3 (드라이버/네이티브 풀 회수)**:
     - `zigdriver`: 현재 슬롯이 공유 아레나에 미제출 바이트를 들고 있지 않은 깨끗한 상태에서 `ggfx_device_trim`을 호출해 Vulkan 빈 64 MiB 블록·고수위 `ReadbackBuffer`(16 MiB 상한 초과 일회성 버퍼 포함)·유휴 공유 청크를 해제한다(활성 공유 아레나 재매핑 시 Go `shared` 포인터 동시 갱신).
     - Go WebGL `tmpArrayBuffer` 축소, Go/Zig DComp 과대 스왑체인 축소 예약, `commandQueue` 커맨드 객체 풀·`q.commands`·`ManagedBytes` 바이트 풀 정리를 완료한다.

---

## 4. 실질 동작 검증 및 퍼즈·결함 주입 테스트 전략

약한 불변식이나 단순 라인 커버리지 테스트를 배제하고 **참조 오라클 대조·결정론적 실패 주입·소유권 경계 검증**으로 구성한다.

### 4.1 Go 참조 오라클 차분 퍼징 & 상태 전이 검증
1. **센티넬 경계 Mipmap 픽셀 차분 퍼저 (`internal/render`)**:
   - 단순 `!Empty()` 검사 대신, 서브이미지 바깥 영역을 고유 센티넬 색상(예: 마젠타)으로 채운 홀수·비정렬 크기의 부모 텍스처를 축소 렌더링하여 **(a) 센티넬 색상 누출 `0`**, **(b) 경계 `±ε`·`ClampToZero`·`Repeat`에서 CPU 참조 샘플러와의 픽셀 오차 허용 범위 내 일치**를 퍼징 검증한다.
2. **벡터 초대형 AA 타일링 와인딩 오라클 퍼저 (`vector`)**:
   - 테스트용 작은 `MaxImageSize`(`256`/`512`)를 주입하고, **타일 바깥에만 외곽선이 존재하는 포함 사각형·구멍(hole)·자기 교차·반대 방향 서브패스·2차 베지어 곡선**을 `NonZero` 및 `EvenOdd` 두 규칙과 AA 8샘플로 렌더링해 비타일링 기준 영상 및 CPU 와인딩 오라클과 픽셀 일치성을 검증한다.
3. **2D WGSL & 7-bit 내부 유니폼 동치 퍼저 (`internal/shader`, `internal/graphicscommand`)**:
   - `FuzzCompile2D` 컴파일 안정성 검증과 함께, `clear(uniforms[:72])` + 7-bit 마스크 선택 기록 결과가 기존 `전체 기록 + FilterInternalUniforms` 출력과 **72 dword 바이트 단위로 100% 일치**하고 머지/버전 캐시(`sameInternal`) 판정이 동일함을 검증한다.
4. **아틀라스 2패스 할당 & 패킹 불변식 퍼저 (`internal/packing`, `internal/atlas`)**:
   - 임의 할당/해제 시퀀스에서 비겹침·가지치기 완전성·형제 페이지 여유 시 첫 페이지 미확장·내부 복사 중 대기 글리프 쓰기 보존을 검증한다.

### 4.2 Zig 바이너리 퍼징 & 전수 OOM / API 실패 주입 (`zig build test`)
1. **Go 인코더 시드 기반 `replayer` 왕복 퍼저 (`std.testing.fuzz`)**:
   - 실제 Go 인코더가 생성한 유효 배치를 코퍼스 시드로 삼아 변이된 `(cmds, payload, cmd_count)` 입력에 대해 **(a) Pass 1 실패 시 `beginBatch` 미호출**, **(b) 유효 prefix + 실패 suffix 시 `HandleUndo` 롤백 후 핸들 테이블/시리얼 무결성**, **(c) `AllocatorState` 메모리 누수 `0`**을 검증한다.
2. **`std.testing.checkAllAllocationFailures` + GPU/WSI N번째 실패 주입 Shim**:
   - `vulkan/memory.zig` 할당·분할·해제 전 경로에 OOM을 주입해 `sum(allocated) + sum(free_regions) == block.size` 보존 및 `free()` 무할당 불변식을 증명한다.
   - `ensureSwapchain` 및 DX12 `SwapChain.resize`의 N번째 API 호출(`vkCreateSwapchainKHR`, `vkCreateImageView`, `vkCreateSemaphore`, `ResizeBuffers`, `GetBuffer`)에 실패를 주입해 retired 핸들 재접근·이중 파괴·null 트랩 부재를 검증한다.
3. **Vulkan `writePixels` 영역 병합 참조 격자 검증**:
   - 교차/비교차 영역·행 패딩·버퍼 경계가 섞인 입력을 순차 참조 모델과 대조해 바이트 단위 픽셀 일치 및 단일 복사 내 영역 쌍별 서로소(VUID-12483)를 검증한다.

### 4.3 결정론적 배리어 기반 동시성·결함 상태 모델 테스트 (`-race` & `drivertest`)
1. **커맨드 큐 TOCTOU 배리어 테스트**: 채널 배리어로 비동기 `Flush(false)` 실패 시점을 `ReadPixels`/`RunExternal` 진입 직전과 직후 양쪽에 결정론적으로 고정해 호출자 버퍼 레이스 `0` 및 미실행 `dispose*` 보존을 `-race`로 검증한다.
2. **`displayPacer` 콜백 진입 배리어 테스트**: `stopIdle`/`releaseDisplayLink` 실행 도중 콜백이 진입하도록 고정해 데드락 부재와 즉시 깨어남을 검증한다.
3. **`drivertest` 공통 적합성 확장**: 전 백엔드 이중 `Dispose()` 멱등성, `DrawExternally`(더티 타일 + 버퍼링된 쓰기 선행 후 외부 렌더 보존), `Trim()` 전후 리소스 무결성, 3D Depth/Cull/정점 `b1` 실제 픽셀 검증.

---

## 5. 빌드 무결성 보장 실행 단계 (Execution Waves)

인터페이스나 C 헤더만 먼저 바꾸고 구현을 나중 Wave로 미뤄 `main` 브랜치가 깨지거나 임시 호환 스텁을 만드는 일을 막기 위해, **모든 Wave가 단독으로 컴파일·테스트 통과 가능한 수직 슬라이스(Vertical Slice)**가 되도록 순서를 재편한다.

### Wave 0: 오류 분류 확정 및 리팩터링 전 차분/결함 테스트 하네스 구축
- §0.1 복구 가능/치명 오류 경계 및 [ggfx_driver.h](../zig/include/ggfx_driver.h) 스레딩 계약 문서화.
- 센티넬 경계 mipmap 차분 퍼저, 패킹/자유 리스트 속성 테스트, 커맨드 큐 비동기 에러 배리어 재현 테스트, v2 리플레이어 퍼즈 하네스를 먼저 구축해 회귀 감지망 확보.

### Wave 1: ABI 비의존 핵심 버그·동시성·메모리 근본 수정 (즉시 효과)
- **Go 코어**: `RunExternal` 쓰기 플러시 캡슐화(`DriverImage()` 제거), `commandQueueManager.flush` 무조건 `detach` + 프록시 상태 머신 + 미실행 `dispose*` 승계 + `OSThread` 에러 전파/안전 채널 풀, `weakRegistry[T]`(`theLevelsRegistry` ABA 해결 + `pixelCache` 클린 타일 등록/1 MiB 임계값), mipmap `2^L` 격자 정렬 수정.
- **Go 드라이버**: Metal 무락 콜백 `displayPacer` + 렌더 스레드 `SetWindowState` 작업 큐잉 + `reusableRenderPass` 전 첨부 리셋 + `mtl.Buffer` 캐싱 + 멱등 `Dispose`; OpenGL `Initialize` 심볼 로드 분리 + 멱등 `Dispose`; DX12 스왑체인별 즉시 인덱스 갱신 + 실패 시 펜스 `Signal` 보존.
- **Zig 백엔드**: Vulkan `dummy_ubo_buf` `dedicated_hint = true`(**64 MiB 즉시 절감**), `ensureSwapchain` retired 안전 파괴/스테이징, `memory.zig` `live_allocs + 2` 무실패 `free()` + 빈 블록 유예 회수, 셰이더 소유 PSO 맵, `writePixels` 비겹침 병합(VUID-12483); DX12 힙 `*Surface` + 무락 `Present`/`ResizeBuffers` + 리사이즈 오류 안전화; Metal `commitCommandBuffer` 단위 `committed_cleared` + `DrawableState` + `sourceBytesPerImage = 0` + `znear = 0.0`; macOS `pthread_cond_timedwait_relative_np` 및 UTF-8 `Diag` Writer.

### Wave 2: 공개 API 파괴 변경 및 아틀라스·벡터·DX12 구조 개편 (`BC-1`, `BC-2`)
- **BC-1 & BC-2 일괄 반영**: `Uniforms *Uniforms` 단일화(`reflect` 삭제), `Frame.Screen` → `(*Image, bool)`, `ColorSpaceDefault = sRGB`, 멱등·컨텍스트 친화 `Terminate() error`, 공개 `Replayer.Retire()` 삭제, `render` 직교 수명주기 모델 적용.
- **아틀라스·벡터·DX12**: `DiscardPending` 도입, 3D 초기 스크래치 복사 제거, `DrawImages` 전수 사전 검증, `atlas` `AllocNoExtend` 2패스 + `enqueueBlitRegions` 통합(`moveTo` 삭제) + `consolidatePages` 무할당화 + 7-bit 유니폼 마스킹, `vector` 와인딩 보존 초대형 AA 타일링 + `pinnedBytes` + 타겟 우선 루프, Go DX12 Root CBV(`b0`/`b1` `VISIBILITY_ALL`, 256B 제로 링 보장).

### Wave 3: 수직 통합 전환 — `BC-3` + `BC-4`(C ABI v3) + Zig 3D 완비 + End-to-End `Trim()`
- **단일 원자적 전환 묶음**: `graphicsdriver.Graphics`(`Close() error`, `Trim() error`, `Capabilities()`) 승격과 동시에 C 헤더 v3 → Zig `abi`/`root`/`replayer`(2단계 트랜잭션 + `HandleUndo`)·`readySlot()`/`submission_serial`·태그드 `SetVertices`·전 백엔드 3D 파이프라인·`ggfx_device_trim` → Go `zigdriver`(`ggfx_abi_version` 선검증 로더, 미확정 생성 무효화, 비파괴 공유 아레나 폴백/재획득) → 정적 레이아웃 검증·사전빌드 라이브러리를 한 번에 전환한다.
- **형제 저장소 동기화 릴리스 (`ggwd` · `ggui`)**: `ggwd` 유휴 루프 `host.Trim()` 연결·`Frame.Screen` `(img, ok)` 반영·`copycheck` 검증 및 `ggui` `Uniforms` 필드 치환·`zigdriver.LibraryPath` 링커 심볼 호환 확인 후 동시 태그 배포.
