<template>
  <transition name="cap">
    <div v-if="open" class="cap-mask">
      <div class="cap-card" role="dialog" aria-modal="true" aria-label="人机验证">
        <button class="cap-close" type="button" aria-label="关闭" @click="emit('close')">
          <Icon name="close" class="w-3.5 h-3.5" />
        </button>
        <p class="cap-title">安全验证</p>
        <p class="cap-sub">请完成下方人机验证后继续</p>

        <div class="cap-widget">
          <iframe
            ref="frameRef"
            :src="widgetSrc"
            title="人机验证"
            style="border:0;width:304px;height:222px;overflow:hidden"
            scrolling="no"
            @load="onWidgetLoad"
          />
        </div>

        <div class="cap-foot">
          <span class="cap-state" aria-live="polite">{{ stateText }}</span>
        </div>
      </div>
    </div>
  </transition>
</template>

<script setup>
// 第三方人机验证弹窗（cyi-captcha，vivid 同款）：iframe widget 完成验证后
// postMessage 回传 {type:'cyi-captcha', token}，校验来源后 emit('done', {token})，
// 由父组件拿去调 send-code（token 一次性、2 分钟内有效，后端核销）。
// 弹窗每次打开都重挂 iframe 取全新 widget（v-if 重建），消息监听仅在打开期间注册。
import { ref, computed, watch, onBeforeUnmount } from 'vue'
import Icon from './Icon.vue'

const props = defineProps({
  open: Boolean,
  domain: { type: String, default: '' },
  sitekey: { type: String, default: '' }
})
const emit = defineEmits(['done', 'close'])

const stateText = ref('正在加载验证组件')
const frameRef = ref(null)

const widgetOrigin = computed(() => {
  try { return new URL(props.domain).origin } catch { return '' }
})
const widgetSrc = computed(() =>
  `${(props.domain || '').replace(/\/+$/, '')}/captcha/widget?sitekey=${encodeURIComponent(props.sitekey)}`)

function onWidgetLoad() {
  stateText.value = '请完成人机验证'
}

// 消息归属判定首选 e.source 与 iframe contentWindow 同一性——
// 配置域名发生 http→https 等重定向时 e.origin 会漂移，比对 origin 会误杀；
// source 判不上（个别浏览器给 null）再退回 origin 比对兜底
function onMessage(e) {
  if (!props.open) return
  const frame = frameRef.value
  if (!frame || e.source !== frame.contentWindow) {
    if (!widgetOrigin.value || e.origin !== widgetOrigin.value) return
  }
  let d = e.data
  if (typeof d === 'string') { try { d = JSON.parse(d) } catch { d = null } }
  if (d && d.type === 'cyi-captcha') {
    if (d.token) {
      stateText.value = '验证完成'
      emit('done', { token: d.token })
    } else {
      stateText.value = '验证未通过，请重试'
    }
  }
}

watch(() => props.open, v => {
  if (v) {
    stateText.value = '正在加载验证组件'
    window.addEventListener('message', onMessage)
  } else {
    window.removeEventListener('message', onMessage)
  }
}, { immediate: true })

onBeforeUnmount(() => window.removeEventListener('message', onMessage))
</script>

<style scoped>
.cap-mask {
  position: fixed;
  inset: 0;
  z-index: 200;
  display: grid;
  place-items: center;
  padding: 20px;
  background: rgba(0, 0, 0, 0.3);
  backdrop-filter: blur(8px);
  -webkit-backdrop-filter: blur(8px);
}
.cap-card {
  position: relative;
  width: min(360px, 100%);
  padding: 24px 22px 18px;
  border-radius: 18px;
  background: var(--surface-solid);
  border: 1px solid var(--hairline);
  box-shadow: var(--glass-shadow-lg);
}
.cap-close {
  position: absolute;
  top: 12px;
  right: 12px;
  width: 28px;
  height: 28px;
  border: none;
  border-radius: 9px;
  background: transparent;
  color: var(--fg-3);
  cursor: pointer;
  display: grid;
  place-items: center;
}
.cap-close:hover { background: var(--hover); color: var(--fg); }
.cap-title {
  font-size: 15px;
  font-weight: 800;
  color: var(--fg);
}
.cap-sub {
  margin: 4px 0 14px;
  font-size: 12px;
  color: var(--fg-3);
}
.cap-widget {
  display: grid;
  place-items: center;
  min-height: 222px;
  border-radius: 10px;
  overflow: hidden;
  border: 1px solid var(--hairline);
  background: var(--surface-2);
}
.cap-foot {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-top: 10px;
}
.cap-state { font-size: 11.5px; color: var(--fg-3); }

.cap-enter-active { transition: opacity 0.2s ease; }
.cap-leave-active { transition: opacity 0.15s ease; }
.cap-enter-from, .cap-leave-to { opacity: 0; }
.cap-enter-active .cap-card { animation: capPop 0.25s ease; }
@keyframes capPop {
  from { opacity: 0; transform: translateY(10px) scale(0.97); }
  to { opacity: 1; transform: translateY(0) scale(1); }
}
</style>
