<script setup lang="ts">
import { computed, reactive, watch } from 'vue'
import { ElMessage } from 'element-plus'
import { Plus, Delete } from '@element-plus/icons-vue'
import { useI18n } from 'vue-i18n'

import type {
  ClusterSummary,
  CreateInstanceDisk,
  CreateInstanceRequest,
  InstanceDetail,
  InstanceImage,
  NetworkResource,
  UpdateInstanceRequest,
} from '@/api/types'
import SizeInput from '@/components/SizeInput.vue'
import { useInstancesStore } from '@/stores/instances'
import { errorMessage } from '@/utils/errors'
import { formatBytes } from '@/utils/format'
import { parseSize, validDeviceName, validGuestPath } from '@/utils/size'

const props = withDefaults(
  defineProps<{
    modelValue: boolean
    mode: 'create' | 'edit'
    clusters: ClusterSummary[]
    cluster?: string
    instance?: InstanceDetail | null
  }>(),
  {
    cluster: '',
    instance: null,
  },
)

const emit = defineEmits<{
  'update:modelValue': [value: boolean]
  saved: [detail: InstanceDetail]
}>()

const instances = useInstancesStore()
const { t } = useI18n()

const form = reactive({
  cluster: '',
  name: '',
  type: 'container' as 'container' | 'virtual-machine',
  image: '',
  description: '',
  profiles: ['default'] as string[],
  cpu: '',
  memory: '',
  rootDiskSize: '',
  storagePool: '',
  network: '',
  networkMember: '',
  ipv4: '',
  ipv6: '',
  start: true,
  disks: [] as Array<{ name: string; path: string; size: string }>,
})

const memorySize = computed(() => parseSize(form.memory, { allowPercent: true }))
const rootDiskSize = computed(() => parseSize(form.rootDiskSize))

function addDisk(): void {
  const index = form.disks.length
  form.disks.push({ name: `data${index}`, path: `/data${index === 0 ? '' : index}`, size: '' })
}

function removeDisk(index: number): void {
  form.disks.splice(index, 1)
}

function diskError(disk: { name: string; path: string; size: string }, index: number): string {
  const name = disk.name.trim()
  if (!name || !disk.path.trim()) {
    return t('validation.required')
  }
  if (!validDeviceName(name) || name === 'root' || name === 'eth0') {
    return t('validation.deviceNameFormat')
  }
  if (form.disks.some((other, otherIndex) => otherIndex !== index && other.name.trim() === name)) {
    return t('validation.duplicateDevice')
  }
  if (!validGuestPath(disk.path.trim())) {
    return t('validation.pathFormat')
  }
  if (disk.size.trim() && !parseSize(disk.size).valid) {
    return t('validation.sizeFormat')
  }
  return ''
}

const visible = computed({
  get: () => props.modelValue,
  set: (value: boolean) => emit('update:modelValue', value),
})

const isEdit = computed(() => props.mode === 'edit')
const title = computed(() => (isEdit.value ? t('form.editTitle') : t('form.createTitle')))
const clusterLocked = computed(() => Boolean(props.cluster))
const onlineClusters = computed(() => props.clusters.filter((cluster) => cluster.online))

// Live cluster capacity so memory/disk inputs show how much headroom exists.
const clusterCapacity = computed(() =>
  props.clusters.find((cluster) => cluster.name === form.cluster),
)
const memoryCapacityHint = computed(() => {
  const memory = clusterCapacity.value?.memory
  if (!memory) return ''
  return t('form.memoryCapacityHint', {
    used: formatBytes(memory.used),
    total: formatBytes(memory.total),
  })
})
const storageCapacityHint = computed(() => {
  const storage = clusterCapacity.value?.storage
  if (!storage) return ''
  return t('form.storageCapacityHint', {
    used: formatBytes(storage.used),
    total: formatBytes(storage.total),
  })
})

const selectedStoragePool = computed(() =>
  pools.value.find((pool) => pool.name === form.storagePool))
const storageQuotaHint = computed(() => {
  const pool = selectedStoragePool.value
  if (!pool) {
    return ''
  }
  if (pool.quota_supported === false) {
    return pool.quota_reason
      ? t('form.storageQuotaUnenforcedReason', { reason: pool.quota_reason })
      : t('form.storageQuotaUnenforced')
  }
  // Older backends do not send the flag; keep the dir-driver warning.
  if (pool.quota_supported === undefined && pool.driver === 'dir') {
    return t('form.storageQuotaUnenforced')
  }
  return ''
})
const images = computed(() => instances.images(form.cluster))
const filteredImages = computed(() =>
  images.value.filter((image) => !image.type || image.type === form.type),
)
const pools = computed(() => instances.resources(form.cluster)?.storage_pools ?? [])
const networks = computed(() => instances.resources(form.cluster)?.networks ?? [])
// Fleet overlay bridges are host bridges, so Incus does not report them as
// networks. Merge them in so instances can be attached to the private network.
const overlayNetworks = computed<NetworkResource[]>(() =>
  (instances.overlayCache[form.cluster] ?? []).map((overlay) => ({
    name: overlay.bridge,
    type: 'bridge',
    managed: false,
    ipv4: overlay.subnet,
    used_by: [],
    locations: [],
  })),
)
// Physical NICs live on one member; selecting one pins the instance there.
const selectedNetworkMember = computed(() => {
  const selected = networks.value.find((network) => network.name === form.network)
  if (!selected || selected.managed) {
    return ''
  }
  return selected.locations.length === 1 ? selected.locations[0] : ''
})

const isPhysicalNetwork = computed(() => {
  if (nicDevice.value?.device.nictype === 'macvlan') {
    return true
  }

  const selected = networks.value.find((network) => network.name === form.network)
  return Boolean(selected && !selected.managed)
})

// Dropdown grouping: managed networks span the whole cluster, while a
// physical NIC exists on one member only. Listing every member's NICs flat
// turned the cluster-level form into an indistinguishable mix, so physical
// NICs render under one group per member (#13 F6/F7 follow-up).
const networkGroups = computed(() => {
  const managed = networks.value.filter((network) => network.managed)
  const groups: { label: string; options: typeof networks.value }[] = []

  if (managed.length > 0) {
    groups.push({ label: t('form.managedNetworks'), options: managed })
  }

  const byLocation = new Map<string, typeof networks.value>()
  for (const network of networks.value) {
    if (network.managed) {
      continue
    }
    const location =
      network.locations.length > 0 ? network.locations.join(', ') : t('cluster.unknownMember')
    const bucket = byLocation.get(location)
    if (bucket) {
      bucket.push(network)
    } else {
      byLocation.set(location, [network])
    }
  }
  const physical = [...byLocation.entries()].sort((a, b) => a[0].localeCompare(b[0]))
  for (const [location, options] of physical) {
    groups.push({ label: t('form.physicalNetworksOn', { member: location }), options })
  }

  // Overlay bridges are fleet-managed host bridges; Incus does not list them as
  // networks, so add them as a dedicated group.
  const known = new Set(networks.value.map((network) => network.name))
  const overlays = overlayNetworks.value.filter((network) => !known.has(network.name))
  if (overlays.length > 0) {
    groups.push({ label: t('form.overlayNetworks'), options: overlays })
  }

  return groups
})

let pendingCluster = ''

const nicDevice = computed(() => {
  if (!props.instance) {
    return null
  }

  const entry = Object.entries(props.instance.devices).find(([, device]) => device.type === 'nic')
  return entry ? { name: entry[0], device: entry[1] } : null
})

function resetForm(): void {
  form.cluster = props.cluster || onlineClusters.value[0]?.name || ''
  form.name = ''
  form.type = 'container'
  form.image = ''
  form.description = ''
  form.profiles = ['default']
  form.cpu = ''
  form.memory = ''
  form.rootDiskSize = ''
  form.storagePool = ''
  form.network = ''
  form.ipv4 = ''
  form.ipv6 = ''
  form.start = true
  form.disks = []

  if (!isEdit.value || !props.instance) {
    return
  }

  const detail = props.instance
  form.cluster = detail.cluster
  form.name = detail.name
  form.type = detail.type === 'virtual-machine' ? 'virtual-machine' : 'container'
  form.description = detail.description ?? ''
  form.profiles = detail.profiles.length > 0 ? [...detail.profiles] : ['default']
  form.cpu = detail.config['limits.cpu'] ?? ''
  form.memory = detail.config['limits.memory'] ?? ''
  form.rootDiskSize = detail.devices.root?.size ?? ''
  form.storagePool = detail.storage_pool ?? ''

  if (nicDevice.value) {
    form.network = nicDevice.value.device.network ?? nicDevice.value.device.parent ?? ''
    form.ipv4 = nicDevice.value.device['ipv4.address'] ?? ''
    form.ipv6 = nicDevice.value.device['ipv6.address'] ?? ''
  }
}

function imageLabel(image: InstanceImage): string {
  const name = image.aliases[0] || image.os || image.fingerprint.slice(0, 12)
  const release = image.release ? ` ${image.release}` : ''
  return `${name}${release} · ${image.type || 'container'} · ${formatBytes(image.size)}`
}

async function loadClusterResources(cluster: string): Promise<void> {
  if (!cluster || pendingCluster === cluster) {
    return
  }

  pendingCluster = cluster
  try {
    await Promise.all([
      instances.fetchImages(cluster),
      instances.fetchResources(cluster),
      instances.fetchProfiles(cluster),
    ])
  } finally {
    pendingCluster = ''
  }

  if (isEdit.value) {
    return
  }

  const poolNames = instances.resources(cluster)?.storage_pools.map((pool) => pool.name) ?? []
  if (!form.storagePool || !poolNames.includes(form.storagePool)) {
    form.storagePool = poolNames[0] ?? ''
  }

  const networkNames = instances.resources(cluster)?.networks.map((network) => network.name) ?? []
  if (!form.network || !networkNames.includes(form.network)) {
    form.network = networkNames[0] ?? ''
  }
}

watch(
  () => props.modelValue,
  (open) => {
    if (!open) {
      return
    }

    resetForm()
    if (form.cluster) {
      void loadClusterResources(form.cluster)
    }
  },
  { immediate: true },
)

watch(
  () => form.cluster,
  (cluster, previous) => {
    if (!cluster || cluster === previous) {
      return
    }

    void loadClusterResources(cluster)
  },
)

watch(
  () => form.type,
  () => {
    const selected = images.value.find((image) => image.fingerprint === form.image)
    if (selected && selected.type && selected.type !== form.type) {
      form.image = ''
    }
  },
)

function createRequest(): CreateInstanceRequest {
  const request: CreateInstanceRequest = {
    name: form.name.trim(),
    type: form.type,
    image: form.image,
    start: form.start,
  }

  if (form.description.trim()) {
    request.description = form.description.trim()
  }

  const profiles = form.profiles.map((profile) => profile.trim()).filter(Boolean)
  if (profiles.length > 0) {
    request.profiles = profiles
  }
  if (form.cpu.trim()) {
    request.cpu = form.cpu.trim()
  }
  if (form.memory.trim()) {
    request.memory = memorySize.value.value
  }
  if (form.rootDiskSize.trim()) {
    request.root_disk_size = rootDiskSize.value.value
  }
  const disks: CreateInstanceDisk[] = form.disks.map((disk) => ({
    name: disk.name.trim(),
    path: disk.path.trim(),
    size: disk.size.trim() ? parseSize(disk.size).value : undefined,
  }))
  if (disks.length > 0) {
    request.disks = disks
  }
  if (form.storagePool) {
    request.storage_pool = form.storagePool
  }
  if (form.network) {
    request.network = form.network
  }
  if (selectedNetworkMember.value) {
    request.member = selectedNetworkMember.value
  }
  if (form.ipv4.trim()) {
    request.ipv4 = form.ipv4.trim()
  }
  if (form.ipv6.trim()) {
    request.ipv6 = form.ipv6.trim()
  }

  return request
}

function updateRequest(): UpdateInstanceRequest {
  const request: UpdateInstanceRequest = {
    description: form.description,
    cpu: form.cpu.trim(),
    memory: memorySize.value.value,
    root_disk_size: rootDiskSize.value.value,
  }

  if (nicDevice.value) {
    request.device = nicDevice.value.name
    const currentNetwork = nicDevice.value.device.network ?? nicDevice.value.device.parent ?? ''
    if (form.network && form.network !== currentNetwork) {
      request.network = form.network
    }

    // Physical NICs take their addresses from the LAN DHCP server; sending
    // device-level addresses would silently do nothing, so they stay editable
    // only for managed networks.
    if (!isPhysicalNetwork.value) {
      request.ipv4 = form.ipv4.trim()
      request.ipv6 = form.ipv6.trim()
    }
  }

  return request
}

function validate(): string {
  if (!isEdit.value) {
    if (!form.cluster) {
      return t('form.selectClusterFirst')
    }
    if (!form.name.trim()) {
      return t('form.validationName')
    }
    if (!form.image) {
      return t('form.validationImage')
    }
  }

  if (form.memory.trim() && !memorySize.value.valid) {
    return t('validation.sizeFormat')
  }
  if (form.rootDiskSize.trim() && !rootDiskSize.value.valid) {
    return t('validation.sizeFormat')
  }
  if (form.ipv4.trim() && !validIPv4(form.ipv4)) {
    return t('validation.ipv4Format')
  }
  for (const [index, disk] of form.disks.entries()) {
    const error = diskError(disk, index)
    if (error) {
      return error
    }
  }

  return ''
}

/** Accepts plain IPv4 or CIDR used by Incus device addresses. */
function validIPv4(value: string): boolean {
  const [address, prefix, ...rest] = value.trim().split('/')
  if (!address || rest.length > 0) {
    return false
  }
  if (prefix !== undefined && (!/^\d{1,2}$/.test(prefix) || Number(prefix) > 32)) {
    return false
  }
  const parts = address.split('.')
  return parts.length === 4 && parts.every((part) => /^\d{1,3}$/.test(part) && Number(part) <= 255)
}

async function submit(): Promise<void> {
  const validation = validate()
  if (validation) {
    ElMessage.error(validation)
    return
  }

  try {
    const detail = isEdit.value
      ? await instances.updateInstance(form.cluster, form.name, updateRequest())
      : await instances.createInstance(form.cluster, createRequest())

    ElMessage.success(
      isEdit.value
        ? t('form.updated', { name: detail.name })
        : t('form.created', { name: detail.name }),
    )
    emit('saved', detail)
    visible.value = false
  } catch (err) {
    ElMessage.error(t('form.failed', { error: errorMessage(err) }))
  }
}
</script>

<template>
  <el-dialog v-model="visible" :title="title" width="640px" destroy-on-close>
    <el-form label-position="top" class="instance-form" @submit.prevent="submit">
      <div class="form-grid">
        <el-form-item v-if="!clusterLocked && !isEdit" :label="t('form.cluster')">
          <el-select v-model="form.cluster" style="width: 100%">
            <el-option
              v-for="option in onlineClusters"
              :key="option.name"
              :label="option.display_name"
              :value="option.name"
            />
          </el-select>
        </el-form-item>

        <el-form-item :label="t('form.name')">
          <el-input v-model="form.name" :disabled="isEdit" :placeholder="t('form.namePlaceholder')" />
          <p class="field-hint">{{ t('form.nameHint') }}</p>
        </el-form-item>

        <el-form-item v-if="!isEdit" :label="t('form.type')">
          <el-radio-group v-model="form.type">
            <el-radio-button value="container">{{ t('common.container') }}</el-radio-button>
            <el-radio-button value="virtual-machine">
              {{ t('common.virtualMachine') }}
            </el-radio-button>
          </el-radio-group>
        </el-form-item>

        <el-form-item v-if="!isEdit" :label="t('form.image')" class="form-span">
          <el-select
            v-model="form.image"
            filterable
            :loading="instances.imagesLoading"
            :placeholder="t('form.imagePlaceholder')"
            style="width: 100%"
          >
            <el-option
              v-for="image in filteredImages"
              :key="image.fingerprint"
              :label="imageLabel(image)"
              :value="image.fingerprint"
            />
          </el-select>
          <p class="field-hint">
            {{ instances.imagesLoading ? t('form.loadingImages') : t('form.imageHint') }}
          </p>
        </el-form-item>

        <el-form-item :label="t('form.description')" class="form-span">
          <el-input
            v-model="form.description"
            :placeholder="t('form.descriptionPlaceholder')"
          />
        </el-form-item>

        <el-form-item v-if="!isEdit" :label="t('form.profiles')" class="form-span">
          <el-select
            v-model="form.profiles"
            multiple
            filterable
            allow-create
            default-first-option
            :loading="instances.profilesLoading"
            :placeholder="t('form.profilesPlaceholder')"
            style="width: 100%"
          >
            <el-option
              v-for="profile in instances.profiles(form.cluster)"
              :key="profile.name"
              :label="profile.description ? `${profile.name} · ${profile.description}` : profile.name"
              :value="profile.name"
            />
          </el-select>
          <p class="field-hint">{{ t('form.profilesHint') }}</p>
        </el-form-item>

        <el-form-item :label="t('form.cpu')">
          <el-input v-model="form.cpu" :placeholder="t('form.cpuPlaceholder')" />
          <p class="field-hint">{{ t('form.cpuHint') }}</p>
        </el-form-item>

        <el-form-item :label="t('form.memory')">
          <SizeInput
            v-model="form.memory"
            :units="['MiB', 'GiB', '%']"
            :placeholder="t('form.memoryPlaceholder')"
          />
          <p class="field-hint">{{ t('validation.memoryHint') }}</p>
          <p v-if="memoryCapacityHint" class="field-hint">{{ memoryCapacityHint }}</p>
          <p v-if="form.memory.trim() && !memorySize.valid" class="field-error">
            {{ t('validation.sizeFormat') }}
          </p>
        </el-form-item>

        <el-form-item :label="t('form.rootDisk')">
          <SizeInput
            v-model="form.rootDiskSize"
            :units="['GiB', 'TiB']"
            default-unit="GiB"
            :placeholder="t('form.rootDiskPlaceholder')"
          />
          <p class="field-hint">{{ t('validation.diskHint') }}</p>
          <p v-if="storageCapacityHint" class="field-hint">{{ storageCapacityHint }}</p>
          <p v-if="storageQuotaHint" class="field-hint field-warn">{{ storageQuotaHint }}</p>
          <p v-if="form.rootDiskSize.trim() && !rootDiskSize.valid" class="field-error">
            {{ t('validation.sizeFormat') }}
          </p>
        </el-form-item>

        <el-form-item v-if="!isEdit" :label="t('form.storagePool')">
          <el-select v-model="form.storagePool" style="width: 100%">
            <el-option
              v-for="pool in pools"
              :key="pool.name"
              :label="`${pool.name} · ${pool.driver}`"
              :value="pool.name"
            />
          </el-select>
        </el-form-item>

        <el-form-item v-if="!isEdit" :label="t('form.extraDisks')" class="form-span">
          <div class="disk-list">
            <div v-for="(disk, index) in form.disks" :key="index" class="disk-row">
              <el-input v-model="disk.name" :placeholder="t('form.diskNamePlaceholder')" />
              <el-input v-model="disk.path" :placeholder="t('form.diskPathPlaceholder')" />
              <SizeInput
                v-model="disk.size"
                :units="['GiB', 'TiB']"
                default-unit="GiB"
                :placeholder="t('form.diskSizePlaceholder')"
              />
              <el-button link type="danger" :icon="Delete" @click="removeDisk(index)">
                {{ t('form.removeDisk') }}
              </el-button>
              <p v-if="diskError(disk, index)" class="field-error disk-error">
                {{ diskError(disk, index) }}
              </p>
            </div>
            <el-button :icon="Plus" @click="addDisk">{{ t('form.addDisk') }}</el-button>
          </div>
          <p class="field-hint">{{ t('form.extraDisksHint') }}</p>
        </el-form-item>

        <el-form-item :label="t('form.network')">
          <el-select
            v-model="form.network"
            :placeholder="t('form.networkPlaceholder')"
            clearable
            style="width: 100%"
          >
            <el-option-group v-for="group in networkGroups" :key="group.label" :label="group.label">
              <el-option
                v-for="network in group.options"
                :key="network.name"
                :label="
                  network.managed
                    ? `${network.name} · ${network.type}`
                    : t('form.networkPhysical', { name: network.name })
                "
                :value="network.name"
              />
            </el-option-group>
          </el-select>
          <p v-if="isPhysicalNetwork" class="field-hint">
            {{ t('form.networkPhysicalHint') }}
          </p>
          <p v-else-if="form.network" class="field-hint">
            {{ t('form.networkManagedHint', { name: form.network }) }}
          </p>
          <p v-else class="field-hint">{{ t('form.networkNoneHint') }}</p>
        </el-form-item>

        <template v-if="!isPhysicalNetwork">
          <el-form-item :label="t('form.ipv4')">
            <el-input v-model="form.ipv4" :placeholder="t('form.ipv4Placeholder')" />
            <p v-if="isEdit && instance?.type === 'virtual-machine'" class="field-hint">
              {{ t('form.vmAddressHint') }}
            </p>
          </el-form-item>

          <el-form-item :label="t('form.ipv6')">
            <el-input v-model="form.ipv6" :placeholder="t('form.ipv6Placeholder')" />
          </el-form-item>
        </template>

        <el-form-item v-if="!isEdit" class="form-span">
          <el-checkbox v-model="form.start">{{ t('form.start') }}</el-checkbox>
        </el-form-item>
      </div>

      <p v-if="isEdit" class="field-hint">{{ t('form.editHint') }}</p>
      <p v-if="isEdit" class="field-hint">{{ t('form.extraDisksEditHint') }}</p>
    </el-form>

    <template #footer>
      <el-button @click="visible = false">{{ t('common.cancel') }}</el-button>
      <el-button type="primary" :loading="instances.saving" @click="submit">
        {{ isEdit ? t('form.save') : t('form.create') }}
      </el-button>
    </template>
  </el-dialog>
</template>

<style scoped>
.instance-form {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.form-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 0 18px;
}

.form-span {
  grid-column: 1 / -1;
}

.field-hint {
  margin-top: 4px;
  color: var(--fleet-ink-soft);
  font-size: 12px;
  line-height: 1.45;
}

.field-error {
  margin-top: 4px;
  color: var(--el-color-danger);
  font-size: 12px;
  line-height: 1.45;
}

.disk-list {
  width: 100%;
  display: flex;
  flex-direction: column;
  gap: 8px;
  align-items: flex-start;
}

.disk-row {
  display: grid;
  grid-template-columns: 1fr 1fr 1fr auto;
  gap: 8px;
  width: 100%;
  align-items: start;
}

.disk-row .disk-error {
  grid-column: 1 / -1;
  margin-top: 0;
}

@media (max-width: 720px) {
  .disk-row {
    grid-template-columns: 1fr;
  }
}

@media (max-width: 720px) {
  .form-grid {
    grid-template-columns: 1fr;
  }
}
</style>
