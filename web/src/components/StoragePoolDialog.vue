<script setup lang="ts">
import { computed, reactive, ref, watch } from 'vue'
import { ElMessage } from 'element-plus'
import { useI18n } from 'vue-i18n'

import KeyValueEditor from '@/components/KeyValueEditor.vue'
import type { StoragePoolResource } from '@/api/types'
import { useInstancesStore } from '@/stores/instances'
import { errorMessage } from '@/utils/errors'

const props = withDefaults(
  defineProps<{
    modelValue: boolean
    cluster: string
    pool?: StoragePoolResource | null
  }>(),
  {
    pool: null,
  },
)

const emit = defineEmits<{
  'update:modelValue': [value: boolean]
  saved: [name: string]
}>()

const instances = useInstancesStore()
const { t } = useI18n()

const form = reactive({
  name: '',
  driver: '',
  description: '',
  config: {} as Record<string, string>,
})
const source = reactive({ value: '' })
const sourceRoot = ref('')
const sourceSubdir = ref('')

const visible = computed({
  get: () => props.modelValue,
  set: (value: boolean) => emit('update:modelValue', value),
})

const isEdit = computed(() => Boolean(props.pool))
const title = computed(() => (isEdit.value ? t('admin.editPool') : t('admin.addPool')))
const drivers = ['dir', 'btrfs', 'zfs', 'lvm', 'ceph', 'cephfs']

watch(
  () => props.modelValue,
  (open) => {
    if (!open) {
      return
    }

    form.name = props.pool?.name ?? ''
    form.driver = props.pool?.driver ?? ''
    form.description = props.pool?.description ?? ''
    const config = { ...(props.pool?.config ?? {}) }
    source.value = config['source'] ?? ''
    delete config['source']
    form.config = config
    sourceRoot.value = ''
    sourceSubdir.value = props.pool?.name ?? form.name
    void instances.fetchResources(props.cluster)
  },
  { immediate: true },
)

const hostPathRoots = computed(() => instances.resources(props.cluster)?.host_path_roots ?? [])

/** Compose the pool source from an allowed root and a subdirectory. */
function effectiveSource(): string {
  if (isEdit.value) return source.value.trim()
  const root = sourceRoot.value.trim().replace(/\/+$/, '')
  if (!root) return ''
  const sub = (sourceSubdir.value.trim() || form.name.trim()).replace(/^\/+/, '')
  if (!sub) return ''
  if (sub.split('/').includes('..')) return ''
  return root + '/' + sub
}

function request(): { name?: string; driver?: string; description?: string; config?: Record<string, string> } {
  const config = { ...form.config }
  // A pool's source is immutable: only send it when creating.
  const resolvedSource = isEdit.value ? '' : effectiveSource()
  if (resolvedSource) config['source'] = resolvedSource
  const payload = {
    description: form.description.trim(),
    config: Object.keys(config).length > 0 ? config : undefined,
  }

  if (isEdit.value) {
    return payload
  }

  return { ...payload, name: form.name.trim(), driver: form.driver }
}

function validate(): string {
  if (!isEdit.value) {
    if (!form.name.trim()) {
      return t('admin.validationName')
    }
    if (!form.driver) {
      return t('admin.validationDriver')
    }
    if (sourceSubdir.value.includes('..')) {
      return t('admin.validationSource')
    }
  }

  return ''
}

async function submit(): Promise<void> {
  const validation = validate()
  if (validation) {
    ElMessage.error(validation)
    return
  }

  const name = isEdit.value ? (props.pool?.name ?? '') : form.name.trim()
  try {
    if (isEdit.value) {
      await instances.updateStoragePool(props.cluster, name, request())
    } else {
      await instances.createStoragePool(props.cluster, request())
    }

    ElMessage.success(t('admin.poolSaved', { name }))
    emit('saved', name)
    visible.value = false
  } catch (err) {
    ElMessage.error(errorMessage(err))
  }
}
</script>

<template>
  <el-dialog v-model="visible" :title="title" width="560px" destroy-on-close @submit.prevent="submit">
    <el-form label-position="top">
      <el-form-item :label="t('cluster.poolName')">
        <el-input v-model="form.name" :disabled="isEdit" />
      </el-form-item>

      <el-form-item :label="t('cluster.driver')">
        <el-select
          v-model="form.driver"
          :disabled="isEdit"
          filterable
          style="width: 100%"
        >
          <el-option v-for="driver in drivers" :key="driver" :label="driver" :value="driver" />
        </el-select>
      </el-form-item>

      <el-form-item :label="t('admin.description')">
        <el-input v-model="form.description" />
      </el-form-item>

      <el-form-item :label="t('admin.poolSource')">
        <span v-if="isEdit" class="mono">{{ source.value || '—' }}</span>
        <template v-else>
          <div class="source-grid">
            <el-select v-model="sourceRoot" clearable style="width: 100%">
              <el-option :label="t('admin.poolSourceDefault')" value="" />
              <el-option v-for="root in hostPathRoots" :key="root" :label="root" :value="root" />
            </el-select>
            <el-input
              v-model="sourceSubdir"
              :disabled="!sourceRoot"
              :placeholder="t('admin.poolSourceSubdir')"
            />
          </div>
          <p class="field-hint">{{ t('admin.poolSourceHint') }}</p>
          <p v-if="effectiveSource()" class="field-hint mono">{{ effectiveSource() }}</p>
        </template>
      </el-form-item>

      <el-form-item :label="t('admin.config')">
        <KeyValueEditor
          v-model="form.config"
          :key-placeholder="t('admin.keyPlaceholder')"
          :value-placeholder="t('admin.valuePlaceholder')"
          :add-label="t('admin.addRow')"
        />
      </el-form-item>
    </el-form>

    <template #footer>
      <el-button @click="visible = false">{{ t('common.cancel') }}</el-button>
      <el-button type="primary" :loading="instances.saving" @click="submit">
        {{ isEdit ? t('common.save') : t('common.create') }}
      </el-button>
    </template>
  </el-dialog>
</template>

<style scoped>
.source-grid { display: grid; grid-template-columns: 1fr 1fr; gap: 8px; width: 100%; }
.mono { font-family: var(--fleet-mono, ui-monospace, monospace); font-size: 12px; }
.field-hint {
  margin: 4px 0 0;
  color: var(--el-text-color-secondary);
  font-size: 12px;
}
</style>
