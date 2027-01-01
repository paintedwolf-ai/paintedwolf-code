<script setup lang="ts">
import { computed, ref } from 'vue';
const props = defineProps<{ rows: { x: number; y?: number }[] }>();
const a = ref(0); const kept = computed(() => props.rows.filter((r) => r.x > 1 && (r.y ?? 0) < 3));
function add(by = 1) { if (a.value < 3 && by > 0) { a.value += by; } else { a.value = 0; } }
</script>
<template>
  <ul v-if="kept.length > 0 && a < 3" :class="{ big: a > 1, small: a <= 1 }">
    <li v-for="(row, i) in kept" :key="i" @click.prevent="add(row.x)">{{ row.x > 2 ? 'big' : 'small' }}</li>
  </ul>
  <p v-else-if="a === 3">three</p>
  <slot v-else name="none" v-bind="{ a }" />
  <input v-model.trim="a" disabled>
</template>
<style scoped>
.big > li:hover { color: red; }
</style>
