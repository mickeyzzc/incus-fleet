import { createPinia, setActivePinia } from 'pinia'
import { flushPromises, mount } from '@vue/test-utils'
import ElementPlus, { ElMessage } from 'element-plus'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import { api } from '@/api'
import type { Keystone } from '@/api/types'
import AssetsView from './AssetsView.vue'

const keyFixture: Keystone = {
  id: 'key-1',
  name: 'ops',
  public_key: 'ssh-ed25519 AAAATEST ops',
  comment: '',
  created_at: '2026-11-20T10:00:00Z',
}

async function mountView() {
  const wrapper = mount(AssetsView, { global: { plugins: [ElementPlus] } })
  await flushPromises()
  return wrapper
}

describe('AssetsView dialogs', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.mocked(api.listKeys).mockResolvedValue([keyFixture])
    vi.mocked(api.listScripts).mockResolvedValue([])
    vi.mocked(api.listClusters).mockResolvedValue([])
    vi.mocked(api.listAllImages).mockResolvedValue([])
    vi.mocked(api.listAllISOs).mockResolvedValue([])
  })

  it('parses pasted keys, auto-names them and saves the edited names', async () => {
    vi.mocked(api.createKey).mockResolvedValue(keyFixture)
    const wrapper = await mountView()

    const add = wrapper.findAll('button').find((b) => b.text().includes('Add key'))
    await add!.trigger('click')
    await flushPromises()

    await wrapper
      .find('.el-dialog textarea')
      .setValue('ssh-ed25519 AAAAMINI micke@MickeyMini\nssh-rsa AAAAPC micke@MickeyBeeHomePC')
    await flushPromises()

    const nameInputs = wrapper.findAll('.batch-key-row input.el-input__inner')
    expect(nameInputs).toHaveLength(2)
    expect((nameInputs[0]!.element as HTMLInputElement).value).toBe('micke@MickeyMini')
    await nameInputs[1]!.setValue('home-pc')

    const save = wrapper.findAll('.el-dialog button').find((b) => b.text().includes('Save'))
    await save!.trigger('click')
    await flushPromises()

    expect(api.createKey).toHaveBeenNthCalledWith(1, {
      name: 'micke@MickeyMini',
      public_key: 'ssh-ed25519 AAAAMINI micke@MickeyMini',
    })
    expect(api.createKey).toHaveBeenNthCalledWith(2, {
      name: 'home-pc',
      public_key: 'ssh-rsa AAAAPC micke@MickeyBeeHomePC',
    })
  })

  it('skips keys that are already stored or invalid', async () => {
    const wrapper = await mountView()

    const add = wrapper.findAll('button').find((b) => b.text().includes('Add key'))
    await add!.trigger('click')
    await flushPromises()

    await wrapper.find('.el-dialog textarea').setValue('ssh-ed25519 AAAATEST ops\nnot-a-key')
    await flushPromises()

    const save = wrapper.findAll('.el-dialog button').find((b) => b.text().includes('Save'))
    await save!.trigger('click')
    await flushPromises()

    expect(api.createKey).not.toHaveBeenCalled()
  })

  it('removes a detected row before saving', async () => {
    vi.mocked(api.createKey).mockResolvedValue(keyFixture)
    const wrapper = await mountView()

    const add = wrapper.findAll('button').find((b) => b.text().includes('Add key'))
    await add!.trigger('click')
    await flushPromises()

    await wrapper
      .find('.el-dialog textarea')
      .setValue('ssh-ed25519 AAAAMINI mini\nssh-rsa AAAAPC pc')
    await flushPromises()

    const remove = wrapper.findAll('.batch-key-row button')
    await remove[1]!.trigger('click')
    await flushPromises()

    const save = wrapper.findAll('.el-dialog button').find((b) => b.text().includes('Save'))
    await save!.trigger('click')
    await flushPromises()

    expect(api.createKey).toHaveBeenCalledTimes(1)
    expect(api.createKey).toHaveBeenCalledWith({
      name: 'mini',
      public_key: 'ssh-ed25519 AAAAMINI mini',
    })
  })

  it('keeps the dialog open and reports keys that fail to save', async () => {
    vi.mocked(api.createKey)
      .mockResolvedValueOnce(keyFixture)
      .mockRejectedValueOnce(new Error('duplicate name'))
    const wrapper = await mountView()

    const add = wrapper.findAll('button').find((b) => b.text().includes('Add key'))
    await add!.trigger('click')
    await flushPromises()

    await wrapper
      .find('.el-dialog textarea')
      .setValue('ssh-ed25519 AAAAMINI mini\nssh-rsa AAAAPC pc')
    await flushPromises()

    const save = wrapper.findAll('.el-dialog button').find((b) => b.text().includes('Save'))
    await save!.trigger('click')
    await flushPromises()

    expect(ElMessage.error).toHaveBeenCalled()
    expect(wrapper.find('.el-dialog textarea').exists()).toBe(true)
  })

  it('opens the script dialog', async () => {
    const wrapper = await mountView()

    const add = wrapper.findAll('button').find((b) => b.text().includes('Add script'))
    await add!.trigger('click')
    await flushPromises()

    expect(wrapper.find('.el-dialog').exists()).toBe(true)
  })

  it('opens the image upload dialog', async () => {
    const wrapper = await mountView()

    const upload = wrapper.findAll('button').find((b) => b.text().includes('Upload'))
    await upload!.trigger('click')
    await flushPromises()

    expect(wrapper.find('.el-dialog').exists()).toBe(true)
  })
})
