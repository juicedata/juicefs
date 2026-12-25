/*
 * JuiceFS, Copyright 2026 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */
package io.juicefs;

import jnr.ffi.Pointer;
import jnr.ffi.annotations.LongLong;
import junit.framework.TestCase;

import java.lang.annotation.Annotation;
import java.lang.reflect.Method;
import java.util.Arrays;
import java.util.HashMap;
import java.util.Map;

public class LibjfsAbiTest extends TestCase {
  public void testAllLongValuesAreLongLong() {
    int checked = 0;
    for (Method method : JuiceFileSystemImpl.Libjfs.class.getDeclaredMethods()) {
      if (method.getReturnType() == Long.TYPE) {
        checked++;
        assertNotNull(method.getName() + " return value", method.getAnnotation(LongLong.class));
      }
      Annotation[][] annotations = method.getParameterAnnotations();
      Class<?>[] types = method.getParameterTypes();
      for (int i = 0; i < types.length; i++) {
        if (types[i] == Long.TYPE) {
          checked++;
          assertNotNull(method.getName() + " parameter " + i + " should be @LongLong",
              findLongLong(annotations[i]));
        }
      }
    }
    assertTrue("expected to check native 64-bit values", checked > 40);
  }

  private static LongLong findLongLong(Annotation[] annotations) {
    for (Annotation annotation : annotations) {
      if (annotation instanceof LongLong) {
        return (LongLong) annotation;
      }
    }
    return null;
  }

  public void testInt64ParametersHave64BitJavaTypes() throws Exception {
    Map<String, Class<?>[]> expected = new HashMap<>();
    expected.put("jfs_access", new Class<?>[]{Long.TYPE, Long.TYPE, String.class, Long.TYPE});
    expected.put("jfs_lseek", new Class<?>[]{Long.TYPE, Integer.TYPE, Long.TYPE, Long.TYPE});
    expected.put("jfs_listdir", new Class<?>[]{Long.TYPE, Long.TYPE, String.class, Long.TYPE, Pointer.class, Integer.TYPE});

    for (Method method : JuiceFileSystemImpl.Libjfs.class.getDeclaredMethods()) {
      Class<?>[] want = expected.get(method.getName());
      if (want != null) {
        assertTrue(method.getName() + " parameters " + Arrays.toString(method.getParameterTypes()),
            Arrays.equals(want, method.getParameterTypes()));
      }
    }
  }
}
