<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { RouterLink } from 'vue-router'
import { ApiError, api, type ChatConnector } from '../../data/client'

// 与 AI 配置同一套：保存 → 检测 → 启用。密钥只上送一次，之后页面只知道「已设置」。
// 一个工作区可以接多个机器人：多家企业各用自己的钉钉时各配一个。
const connectors = ref<ChatConnector[]>([])
const loading = ref(true)
const error = ref('')
// busy 记「哪一个机器人正在做什么」，同一时刻只允许一个操作在路上。
const busy = ref('')
const editingId = ref<string>()
const displayName = ref('')
const appKey = ref('')
const appSecret = ref('')
let live = true
onBeforeUnmount(() => {
  live = false
  appSecret.value = ''
})

const editing = computed(() => connectors.value.find((item) => item.id === editingId.value))

const detectionLabels: Record<ChatConnector['detection_status'], string> = {
  pending: '待检测',
  passed: '检测通过',
  failed: '检测失败',
}

function title(connector: ChatConnector) {
  return connector.display_name || connector.app_key
}

async function load() {
  loading.value = true
  error.value = ''
  try {
    const listed = await api.chatConnectors()
    if (live) connectors.value = listed.items
  } catch (caught) {
    if (live) error.value = caught instanceof ApiError ? caught.message : '加载失败'
  } finally {
    if (live) loading.value = false
  }
}
onMounted(load)

function replace(updated: ChatConnector) {
  const index = connectors.value.findIndex((item) => item.id === updated.id)
  if (index >= 0) connectors.value.splice(index, 1, updated)
  else connectors.value.push(updated)
}

async function run(
  connector: ChatConnector,
  name: string,
  action: (id: string) => Promise<ChatConnector>,
) {
  if (busy.value) return
  busy.value = `${connector.id}:${name}`
  error.value = ''
  try {
    const updated = await action(connector.id)
    if (live) replace(updated)
  } catch (caught) {
    if (live) error.value = caught instanceof ApiError ? caught.message : `${name}失败`
  } finally {
    if (live) busy.value = ''
  }
}

function isBusy(connector: ChatConnector, name: string) {
  return busy.value === `${connector.id}:${name}`
}

function startEdit(connector: ChatConnector) {
  editingId.value = connector.id
  displayName.value = connector.display_name
  appKey.value = connector.app_key
  appSecret.value = ''
  error.value = ''
}

function startCreate() {
  editingId.value = undefined
  displayName.value = ''
  appKey.value = ''
  appSecret.value = ''
  error.value = ''
}

async function save() {
  if (busy.value) return
  if (!appKey.value.trim()) {
    error.value = '请填写 AppKey'
    return
  }
  // 编辑已存过密钥的机器人时可以只改名字或 AppKey：留空表示沿用那把。
  if (!appSecret.value && !editing.value?.has_secret) {
    error.value = '请填写 AppSecret'
    return
  }
  const input = {
    display_name: displayName.value.trim(),
    app_key: appKey.value.trim(),
    app_secret: appSecret.value,
  }
  appSecret.value = ''
  busy.value = 'form:保存'
  error.value = ''
  try {
    const saved = editing.value
      ? await api.updateChatConnector(editing.value.id, input)
      : await api.createChatConnector({ platform: 'dingtalk', ...input })
    if (!live) return
    replace(saved)
    startCreate()
  } catch (caught) {
    if (live) error.value = caught instanceof ApiError ? caught.message : '保存失败'
  } finally {
    if (live) busy.value = ''
  }
}

async function remove(connector: ChatConnector) {
  if (busy.value) return
  if (
    !window.confirm(
      `确定删除「${title(connector)}」？连接会停掉、密钥一并清除。已绑定的成员不受影响。`,
    )
  )
    return
  busy.value = `${connector.id}:删除`
  error.value = ''
  try {
    await api.deleteChatConnector(connector.id)
    if (!live) return
    connectors.value = connectors.value.filter((item) => item.id !== connector.id)
    if (editingId.value === connector.id) startCreate()
  } catch (caught) {
    if (live) error.value = caught instanceof ApiError ? caught.message : '删除失败'
  } finally {
    if (live) busy.value = ''
  }
}

function formatMoment(value: string | null | undefined) {
  if (!value) return ''
  const instant = new Date(value)
  if (Number.isNaN(instant.getTime())) return ''
  return new Intl.DateTimeFormat('zh-CN', { dateStyle: 'medium', timeStyle: 'short' }).format(
    instant,
  )
}
</script>

<template>
  <section class="page-stack settings-page">
    <nav class="breadcrumb" aria-label="面包屑">
      <span>系统</span><span aria-hidden="true">/</span><strong>钉钉收单</strong>
    </nav>
    <header class="page-header">
      <div>
        <h1>钉钉收单</h1>
        <p>把单据直接发给钉钉机器人即可进入识别队列，不必先打开网页。</p>
      </div>
    </header>
    <div class="provider-overview">
      <ol class="provider-step-guide" aria-label="配置使用步骤">
        <li>
          <span aria-hidden="true">1</span>
          <div><strong>保存凭据</strong><small>钉钉开放平台应用的 AppKey / AppSecret</small></div>
        </li>
        <li>
          <span aria-hidden="true">2</span>
          <div><strong>检测</strong><small>向钉钉换一次令牌，验证凭据有效</small></div>
        </li>
        <li>
          <span aria-hidden="true">3</span>
          <div><strong>启用</strong><small>建立长连接，成员即可绑定并投递</small></div>
        </li>
      </ol>
    </div>
    <div v-if="error" class="notice notice-danger" role="alert">
      <span aria-hidden="true">!</span><span>{{ error }}</span>
    </div>

    <div v-if="loading" class="panel state-layout" role="status">
      <span class="spinner spinner-large" aria-hidden="true"></span><strong>正在读取配置</strong>
    </div>
    <div v-else class="settings-grid">
      <section class="panel" aria-labelledby="connector-status-title">
        <div class="panel-heading">
          <div>
            <h2 id="connector-status-title">已接入的机器人</h2>
            <p>多家企业各用自己的钉钉时，各配一个机器人。同一个 AppKey 只能配置一次。</p>
          </div>
        </div>
        <div v-if="!connectors.length" class="state-layout compact">
          <strong>尚未配置</strong>
          <span>在右侧填入凭据并保存。</span>
        </div>
        <article
          v-for="connector in connectors"
          :key="connector.id"
          class="connector-item"
          :aria-label="title(connector)"
        >
          <h3 class="connector-title">{{ title(connector) }}</h3>
          <dl class="connector-status">
            <div>
              <dt>AppKey</dt>
              <dd>
                <code>{{ connector.app_key }}</code>
              </dd>
            </div>
            <div>
              <dt>AppSecret</dt>
              <dd>{{ connector.has_secret ? '已设置（不回显）' : '未设置' }}</dd>
            </div>
            <div>
              <dt>所属企业</dt>
              <dd>
                <template v-if="connector.corp_id">已识别</template>
                <small v-else>收到第一条消息后自动识别</small>
              </dd>
            </div>
            <div>
              <dt>检测</dt>
              <dd>
                <span
                  class="status"
                  :data-tone="
                    connector.detection_status === 'passed'
                      ? 'success'
                      : connector.detection_status === 'failed'
                        ? 'danger'
                        : 'warning'
                  "
                  ><span aria-hidden="true">●</span
                  >{{ detectionLabels[connector.detection_status] }}</span
                >
                <small v-if="connector.detection_message">
                  {{ connector.detection_message }}
                  <template v-if="connector.detection_checked_at">
                    · {{ formatMoment(connector.detection_checked_at) }}</template
                  >
                </small>
              </dd>
            </div>
            <div>
              <dt>连接</dt>
              <dd>
                <span class="status" :data-tone="connector.active ? 'success' : 'neutral'"
                  ><span aria-hidden="true">●</span
                  >{{ connector.active ? '已启用' : '未启用' }}</span
                >
              </dd>
            </div>
          </dl>
          <div class="connector-actions">
            <button
              class="button"
              type="button"
              :disabled="Boolean(busy)"
              @click="run(connector, '检测', api.detectChatConnector)"
            >
              {{ isBusy(connector, '检测') ? '检测中…' : '检测凭据' }}
            </button>
            <button
              v-if="!connector.active"
              class="button button-primary"
              type="button"
              :disabled="Boolean(busy) || connector.detection_status !== 'passed'"
              @click="run(connector, '启用', api.activateChatConnector)"
            >
              启用
            </button>
            <button
              v-else
              class="button"
              type="button"
              :disabled="Boolean(busy)"
              @click="run(connector, '停用', api.deactivateChatConnector)"
            >
              停用
            </button>
            <button
              class="button"
              type="button"
              :disabled="Boolean(busy)"
              @click="startEdit(connector)"
            >
              编辑
            </button>
            <button
              class="button button-danger"
              type="button"
              :disabled="Boolean(busy)"
              @click="remove(connector)"
            >
              {{ isBusy(connector, '删除') ? '正在删除…' : '删除' }}
            </button>
          </div>
        </article>
        <p v-if="connectors.some((item) => item.active)" class="form-note connector-note">
          已连接。成员到
          <RouterLink to="/settings/account">账号与密码</RouterLink>
          生成绑定码发给机器人即可开始投递。
        </p>
      </section>

      <section class="panel provider-form-panel" aria-labelledby="connector-form-title">
        <div class="panel-heading">
          <div>
            <h2 id="connector-form-title">
              {{ editing ? `编辑「${title(editing)}」` : '新增机器人' }}
            </h2>
            <p>钉钉开放平台 → 企业内部应用 → 凭证与基础信息。</p>
          </div>
        </div>
        <form class="stack-form" @submit.prevent="save">
          <label class="field-stack"
            ><span>名称（可选）</span
            ><input
              v-model="displayName"
              class="input"
              type="text"
              maxlength="100"
              autocomplete="off"
              placeholder="例如 甲公司，用来分清是哪家企业的机器人" /></label
          ><label class="field-stack"
            ><span>AppKey</span
            ><input
              v-model.trim="appKey"
              class="input"
              type="text"
              maxlength="200"
              autocomplete="off"
              required /></label
          ><label class="field-stack"
            ><span>AppSecret</span
            ><input
              v-model="appSecret"
              class="input"
              type="password"
              maxlength="512"
              autocomplete="off"
              :required="!editing?.has_secret"
              :placeholder="editing?.has_secret ? '留空则沿用已保存的密钥' : ''"
              aria-describedby="connector-secret-note"
          /></label>
          <p id="connector-secret-note" class="form-note">
            加密保存，提交后不回显。<template v-if="editing?.has_secret"
              >只改名称或 AppKey
              时密钥可以留空。保存会重置检测并断开这个机器人的连接，需要重新检测、启用。</template
            >
          </p>
          <button
            class="button button-primary button-block"
            type="submit"
            :disabled="Boolean(busy)"
          >
            {{ busy === 'form:保存' ? '正在保存…' : editing ? '保存修改' : '添加机器人' }}
          </button>
          <button
            v-if="editing"
            class="button button-block"
            type="button"
            :disabled="Boolean(busy)"
            @click="startCreate"
          >
            取消编辑
          </button>
        </form>
      </section>
    </div>
  </section>
</template>
